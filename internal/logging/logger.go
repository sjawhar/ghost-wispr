package logging

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const RequestIDHeader = "X-Request-ID"

type contextKey string

const loggerContextKey contextKey = "ghost_wispr_logger"

const moduleKey = "module"

// New returns a JSON logger that writes to output at level: a slog.Level, or
// a *slog.LevelVar whose level can change while the logger runs. An error
// attribute that holds a provider's error (one with LogAttrs, as
// providererr.Error has) is written as its text and those fields, and a line
// a provider's SDK logs is withheld (appHandler).
func New(output io.Writer, level slog.Leveler) *slog.Logger {
	handlerOptions := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			switch attr.Key {
			case slog.TimeKey:
				attr.Key = "timestamp"
			case slog.MessageKey:
				attr.Key = "message"
			default:
				if attr.Value.Kind() == slog.KindAny {
					if err, ok := attr.Value.Any().(error); ok {
						if fields, ok := providerFields(err); ok {
							attr.Value = fields
						}
					}
				}
			}
			return attr
		},
	}

	return slog.New(appHandler{slog.NewJSONHandler(output, handlerOptions)})
}

// SetDefault makes logger slog's default, and so the log package's. It first
// sets the log package's flags to name each line's caller, so slog's bridge
// records the function that wrote a line (it clears the flags itself), and a
// line a provider's SDK writes with the log package is withheld too
// (appHandler).
func SetDefault(logger *slog.Logger) {
	log.SetFlags(log.Lshortfile)
	slog.SetDefault(logger)
}

// Unleveled returns logger with each record written whatever its level: the
// level of the handler logger has, which the settings' log_level sets,
// decides nothing. Its records still reach that handler's writer, so GET
// /api/logs and the journal see them as any other line. An audit line uses
// it, so a log_level cannot drop the record of something that happened: the
// authorization's AUTH- lines (internal/server) and the line each session
// delete writes (internal/storage).
func Unleveled(logger *slog.Logger) *slog.Logger {
	return slog.New(unleveled{logger.Handler()})
}

// Audit returns the default logger with each record written whatever the
// settings' log_level says (Unleveled). An audit line uses it: the record
// of something that happened, which a level must not drop. Unleveled
// itself stays for a caller that wraps a logger of its own.
func Audit() *slog.Logger {
	return Unleveled(slog.Default())
}

// unleveled is the handler Unleveled wraps a logger's in.
type unleveled struct{ slog.Handler }

func (unleveled) Enabled(context.Context, slog.Level) bool { return true }

func (h unleveled) WithAttrs(attrs []slog.Attr) slog.Handler {
	return unleveled{h.Handler.WithAttrs(attrs)}
}

func (h unleveled) WithGroup(name string) slog.Handler { return unleveled{h.Handler.WithGroup(name)} }

// googleSDKLogging is the variable that turns on the logging of Google's
// SDKs (Drive, Google auth).
const googleSDKLogging = "GOOGLE_SDK_GO_LOGGING_LEVEL"

// WithholdGoogleSDKLogging turns off the logging GOOGLE_SDK_GO_LOGGING_LEVEL
// turns on in Google's SDKs, and reports whether it was on. That logger
// writes straight to stderr, the journal, around the app's logger, and at
// debug it writes each request whole: a folder's name, which holds a
// session's title, or a document's content. Call it before any Google client
// is built.
func WithholdGoogleSDKLogging() bool {
	if os.Getenv(googleSDKLogging) == "" {
		return false
	}
	_ = os.Unsetenv(googleSDKLogging)
	return true
}

// logFielder is an error that names its fields for a log record, as
// providererr.Error does.
type logFielder interface{ LogAttrs() []slog.Attr }

// providerFields is err written as its text and the fields of the provider's
// error it holds, if it holds one.
func providerFields(err error) (slog.Value, bool) {
	var fielder logFielder
	if !errors.As(err, &fielder) {
		return slog.Value{}, false
	}
	return slog.GroupValue(append([]slog.Attr{slog.String("text", err.Error())}, fielder.LogAttrs()...)...), true
}

// providerSDKs are the module paths of the providers' SDKs. A line one of
// them logs can quote what the provider was sent or answered (genai logs a
// stream's read error, and a response it could not map), so its text is
// withheld.
var providerSDKs = []string{
	"google.golang.org/genai",
	"google.golang.org/api",
	"github.com/sashabaranov/go-openai",
	"github.com/anthropics/anthropic-sdk-go",
	"github.com/deepgram/deepgram-go-sdk",
}

// SDKLineWithheld is the message of a record a provider's SDK logged.
const SDKLineWithheld = "a provider's SDK logged a line; its text is withheld: it can quote what the provider was sent or answered"

// appHandler is the handler New builds, and every handler derived from it.
// It writes a record that a provider's SDK logged, found by the function
// that logged it, as SDKLineWithheld and the SDK's path alone. And
// moduleHandler knows by it that a value bound on it is written as slog's
// JSON handler writes it, with no ReplaceAttr that reads a value's type
// other than an error's.
type appHandler struct{ next slog.Handler }

func (h appHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

//nolint:gocritic // slog.Handler's Handle takes the record by value.
func (h appHandler) Handle(ctx context.Context, record slog.Record) error {
	if sdk := providerSDK(record.PC); sdk != "" {
		withheld := slog.NewRecord(record.Time, record.Level, SDKLineWithheld, record.PC)
		withheld.AddAttrs(slog.String("sdk", sdk))
		record = withheld
	}
	return h.next.Handle(ctx, record)
}

func (h appHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return appHandler{h.next.WithAttrs(attrs)}
}

func (h appHandler) WithGroup(name string) slog.Handler {
	return appHandler{h.next.WithGroup(name)}
}

// sdkOfPC caches providerSDK by program counter: a program logs from few
// places.
var sdkOfPC sync.Map

// providerSDK is the path of the provider SDK whose function is at pc, or "".
func providerSDK(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	if sdk, ok := sdkOfPC.Load(pc); ok {
		return sdk.(string)
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	sdk := ""
	for _, path := range providerSDKs {
		if rest, ok := strings.CutPrefix(frame.Function, path); ok && rest != "" && (rest[0] == '.' || rest[0] == '/') {
			sdk = path
			break
		}
	}
	sdkOfPC.Store(pc, sdk)
	return sdk
}

// WithModule returns logger with each record naming module in its "module"
// attribute, after the attributes the logger binds. On a logger that names a
// module already, it names module in that one's place, so a record holds one
// "module" key: with two, a reader keeps whichever its JSON library picks. A
// module named after a group opened is in that group.
//
// On a handler New did not build, once a group opens the module named before
// it stays: a module renamed again after a group opens on such a handler is
// written inside the group, and a second rename at the same depth repeats it.
// That keeps each bound value rendered once, by that handler, under its own
// ReplaceAttr and format (moduleHandler).
func WithModule(logger *slog.Logger, module string) *slog.Logger {
	if logger == nil {
		logger = slog.Default()
	}

	if strings.TrimSpace(module) == "" {
		return logger
	}

	bare := logger.Handler()
	if named, ok := bare.(*moduleHandler); ok {
		if named.bare == nil {
			return slog.New(&moduleHandler{module: module, named: named.named.WithAttrs([]slog.Attr{slog.String(moduleKey, module)})})
		}
		bare = named.bare
	}
	return slog.New(newModuleHandler(bare, module))
}

// moduleHandler writes records through named: bare, which holds every
// attribute but the module, with the module bound last. Each attribute is
// bound once, on bare, and named is bare with the module bound again, so a
// value is rendered once, as it was when it was bound, and naming another
// module binds that one on bare.
//
// Once a group opens, named binds each later attribute itself, as bare does.
// On New's handler, such an attribute is rendered once before either binds it
// (renderAttrs), so both hold the same text. Any other handler must get the
// value as it was bound, so its own ReplaceAttr and format apply, and binding
// it on two handlers would render it twice: such a handler keeps named alone
// (bare is nil) from the group on, and a module renamed on it is bound on
// named, inside the group (WithModule).
type moduleHandler struct {
	bare    slog.Handler // nil on a handler New did not build, once a group opened
	module  string
	named   slog.Handler
	grouped bool // a group opened since the module was bound on named
}

func newModuleHandler(bare slog.Handler, module string) *moduleHandler {
	return &moduleHandler{bare: bare, module: module, named: bare.WithAttrs([]slog.Attr{slog.String(moduleKey, module)})}
}

func (h *moduleHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.named.Enabled(ctx, level)
}

//nolint:gocritic // slog.Handler's Handle takes the record by value.
func (h *moduleHandler) Handle(ctx context.Context, record slog.Record) error {
	return h.named.Handle(ctx, record)
}

func (h *moduleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	switch {
	case len(attrs) == 0:
		return h
	case h.bare == nil:
		return &moduleHandler{module: h.module, named: h.named.WithAttrs(attrs), grouped: true}
	case !h.grouped:
		return newModuleHandler(h.bare.WithAttrs(attrs), h.module)
	}
	renderAttrs(attrs)
	return &moduleHandler{bare: h.bare.WithAttrs(slices.Clone(attrs)), module: h.module, named: h.named.WithAttrs(attrs), grouped: true}
}

func (h *moduleHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	if _, own := h.bare.(appHandler); !own {
		return &moduleHandler{module: h.module, named: h.named.WithGroup(name), grouped: true}
	}
	return &moduleHandler{bare: h.bare.WithGroup(name), module: h.module, named: h.named.WithGroup(name), grouped: true}
}

// renderAttrs renders each value of attrs, in groups too, in place, as
// slog's JSON handler renders it, so each runs once however many handlers
// bind the result: a LogValuer is resolved, and a value of kind Any becomes
// its JSON. A value whose JSON fails becomes slog's "!ERROR:" text, and one
// that panics slog's "!PANIC:" text, or "<nil>" for a nil pointer. An error
// that is no json.Marshaler stays an error, and a *slog.Source stays a
// source, for each handler to write as it does: Error has no effect a record
// can show, the handler writes a source's set fields only, and a handler's
// ReplaceAttr can still read the error.
func renderAttrs(attrs []slog.Attr) {
	for i := range attrs {
		value := attrs[i].Value.Resolve()
		switch value.Kind() {
		case slog.KindGroup:
			group := slices.Clone(value.Group())
			renderAttrs(group)
			value = slog.GroupValue(group...)
		case slog.KindAny:
			value = renderAny(value)
		}
		attrs[i].Value = value
	}
}

func renderAny(value slog.Value) (rendered slog.Value) {
	v := value.Any()
	if _, isSource := v.(*slog.Source); isSource {
		return value
	}
	if _, isError := v.(error); isError {
		if _, marshals := v.(json.Marshaler); !marshals {
			return value
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if pointer := reflect.ValueOf(v); pointer.Kind() == reflect.Pointer && pointer.IsNil() {
				rendered = slog.StringValue("<nil>")
				return
			}
			rendered = slog.StringValue(fmt.Sprintf("!PANIC: %v", r))
		}
	}()
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return slog.StringValue(fmt.Sprintf("!ERROR:%v", err))
	}
	return slog.AnyValue(json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))))
}

func ContextWithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		logger = slog.Default()
	}
	return context.WithValue(ctx, loggerContextKey, logger)
}

func FromContext(ctx context.Context, fallback *slog.Logger) *slog.Logger {
	if logger, ok := ctx.Value(loggerContextKey).(*slog.Logger); ok && logger != nil {
		return logger
	}
	if fallback != nil {
		return fallback
	}
	return slog.Default()
}

func RequestIDMiddleware(base *slog.Logger, generateID func() string) func(http.Handler) http.Handler {
	if base == nil {
		base = slog.Default()
	}
	if generateID == nil {
		generateID = newRequestID
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requestID := generateID()
			w.Header().Set(RequestIDHeader, requestID)

			logger := base.With("request_id", requestID)
			ctx := ContextWithLogger(r.Context(), logger)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// ParseLevel is the level a config names: "debug", "info", "warn" (or
// "warning") or "error", in any case. Any other name is info.
func ParseLevel(level string) slog.Level {
	parsed, _ := LevelNamed(level)
	return parsed
}

// LevelNamed is the level a config names, "debug", "info", "warn" (or
// "warning") or "error" in any case, and whether level is one of them. Any
// other name is info, the level the app logs at for it.
func LevelNamed(level string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

func newRequestID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "request-id-unavailable"
	}
	return hex.EncodeToString(b)
}
