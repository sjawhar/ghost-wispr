package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A line of output can come in any bubble: from a test's log with -v, from a
// library, from the runtime. Its write waits for who reads the tests' output,
// or for the disk that takes it, and the bubble's clock stands still for that
// long. So stdout and stderr of the tests' process are pipes to the witness,
// which writes on what comes: no line waits for more than the witness, whoever
// writes it.

// outputPipe is what the witness needs to relay stdout, stderr or both: the end
// of the pipe to read from, and the file that the lines go on to.
type outputPipe struct {
	name     string
	fds      []int // of the tests' process
	from, to *os.File
}

// takeOutput puts a pipe in the place of stdout and one in that of stderr. If
// the two are one file, so is the pipe, and the lines keep their order.
func takeOutput() ([]outputPipe, error) {
	stdout, errOut := os.Stdout.Stat()
	stderr, errErr := os.Stderr.Stat()
	if err := errors.Join(errOut, errErr); err != nil {
		return nil, err
	}
	pipes := []outputPipe{{name: "stdout", fds: []int{unix.Stdout}}, {name: "stderr", fds: []int{unix.Stderr}}}
	if os.SameFile(stdout, stderr) {
		pipes = []outputPipe{{name: "stdout and stderr", fds: []int{unix.Stdout, unix.Stderr}}}
	}
	for i := range pipes {
		p := &pipes[i]
		to, err := unix.FcntlInt(uintptr(p.fds[0]), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return pipes, err
		}
		p.to = os.NewFile(uintptr(to), p.name)
		from, w, err := os.Pipe()
		if err != nil {
			return pipes, err
		}
		p.from = from
		for _, fd := range p.fds {
			err = errors.Join(err, unix.Dup2(int(w.Fd()), fd))
		}
		if err := errors.Join(err, w.Close()); err != nil {
			return pipes, err
		}
	}
	return pipes, nil
}

// giveBackOutput undoes takeOutput. The witness then reads to the end of each
// pipe.
func giveBackOutput(pipes []outputPipe) {
	for _, p := range pipes {
		for _, fd := range p.fds {
			if p.to != nil {
				_ = unix.Dup2(int(p.to.Fd()), fd)
			}
		}
	}
}

// relayPipes relays each pipe that the witness was started with: their names
// are its arguments, and their files are open from 3 on.
func relayPipes(names []string) *sync.WaitGroup {
	var all sync.WaitGroup
	for i, name := range names {
		from, to := os.NewFile(uintptr(3+2*i), name), os.NewFile(uintptr(4+2*i), name)
		all.Go(func() { relayLines(to, from) })
	}
	return &all
}

// relayLines writes to to what comes from from, until that ends. It reads on
// while a write waits, up to 4,096 reads ahead, and also when to takes no more:
// who writes to from never knows.
func relayLines(to io.Writer, from io.Reader) {
	read := make(chan []byte, 1<<12)
	go func() {
		defer close(read)
		for {
			b := make([]byte, 1<<12)
			n, err := from.Read(b)
			read <- b[:n]
			if err != nil {
				return
			}
		}
	}()
	for b := range read {
		_, _ = to.Write(b)
	}
}

// outputChild is set in the environment of the process that
// TestNoLineOfOutputWaitsForItsReader starts.
const outputChild = "GHOST_WISPR_TEST_OUTPUT_CHILD"

// TestNoLineOfOutputWaitsForItsReader starts itself as a process whose output
// goes to a full pipe that nobody reads. That process writes a line in each
// way, one of them longer than a pipe holds, and tells on a file of its own that
// it is past them. Only then does the test read, and each line is there.
func TestNoLineOfOutputWaitsForItsReader(t *testing.T) {
	if os.Getenv(outputChild) != "" {
		t.Log("a line of the test")
		log.Print("a line of the standard log")
		slog.Info("a line of slog")
		fmt.Println("a line on stdout")
		println("a line of the runtime")
		fmt.Println(strings.Repeat("long", 1<<18))
		past := os.NewFile(3, "past the lines")
		_, err := past.WriteString("past")
		if err := errors.Join(err, past.Close()); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, tc := range []struct {
		name  string
		files int
	}{{"stdout and stderr are one file", 1}, {"they are two", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			var outputs, full []*os.File
			for range tc.files {
				r, w := newPipe(t)
				fd := int(w.Fd())
				err := unix.SetNonblock(fd, true)
				for err == nil {
					_, err = unix.Write(fd, []byte{'\n'})
				}
				if err != unix.EAGAIN {
					t.Fatalf("fill a pipe: %v", err)
				}
				if err := unix.SetNonblock(fd, false); err != nil {
					t.Fatal(err)
				}
				outputs, full = append(outputs, r), append(full, w)
			}
			past, tell := newPipe(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestNoLineOfOutputWaitsForItsReader$", "-test.v")
			cmd.Env = append(os.Environ(), outputChild+"=1")
			cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = full[0], full[tc.files-1], []*os.File{tell}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for _, f := range append(full, tell) {
				_ = f.Close()
			}
			// Longer than any stop of the machine that these tests have met.
			if err := past.SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(past); err != nil || string(got) != "past" {
				_ = cmd.Process.Kill()
				t.Fatalf("with nobody at its output, the process did not get past its lines: %q, %v", got, err)
			}
			read, all := make([][]byte, tc.files), sync.WaitGroup{}
			for i, r := range outputs {
				all.Go(func() { read[i], _ = io.ReadAll(r) })
			}
			all.Wait()
			text := string(bytes.Join(read, nil))
			if err := cmd.Wait(); err != nil {
				t.Errorf("the process ended with %v", err)
			}
			text = strings.Replace(text, strings.Repeat("long", 1<<18), "a long line", 1)
			for _, line := range []string{"a long line", "a line of the test", "a line of the standard log", "a line of slog", "a line on stdout", "a line of the runtime", "--- PASS: TestNoLineOfOutputWaitsForItsReader"} {
				if strings.Count(text, line) != 1 {
					t.Errorf("%q did not come once; the output: %s", line, strings.TrimSpace(text))
				}
			}
		})
	}
}

// newPipe gives the ends of a pipe that the test's end closes.
func newPipe(t *testing.T) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.Close(), w.Close() })
	return r, w
}
