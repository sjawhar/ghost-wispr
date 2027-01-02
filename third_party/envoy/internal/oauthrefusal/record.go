package oauthrefusal

import (
	"context"
	"io"
	"net/http"

	"golang.org/x/oauth2"
)

func Record(ctx context.Context, answered *Recorder) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, Client(oauth2.NewClient(ctx, nil), answered))
}

func Client(base *http.Client, answered *Recorder) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	wrapped := *base
	answered.base = wrapped.Transport
	if answered.base == nil {
		answered.base = http.DefaultTransport
	}
	wrapped.Transport = answered
	return &wrapped
}

type Recorder struct {
	Host   string
	Status int
	base   http.RoundTripper
	body   *readOf
}

func (r *Recorder) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := r.base.RoundTrip(request)
	r.Host, r.Status, r.body = request.URL.Host, 0, nil
	if response != nil {
		r.Status = response.StatusCode
		r.body = &readOf{ReadCloser: response.Body, keep: response.StatusCode/100 != 2}
		response.Body = r.body
	}
	return response, err
}

func (r *Recorder) ReadErr() error {
	if r.body == nil {
		return nil
	}
	return r.body.err
}

func (r *Recorder) Answer() []byte {
	if r.body == nil {
		return nil
	}
	return r.body.kept
}

const answerKept = 64 << 10

type readOf struct {
	io.ReadCloser
	keep bool
	err  error
	kept []byte
}

func (r *readOf) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if room := answerKept - len(r.kept); r.keep && room > 0 {
		r.kept = append(r.kept, p[:min(n, room)]...)
	}
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}
