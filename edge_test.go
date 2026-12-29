package log_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goloop/log/v2"
	"github.com/goloop/log/v2/layout"
	"github.com/goloop/log/v2/level"
	"github.com/goloop/trit/v2"
)

func edgeLogger(text trit.Trit, l layout.Layout) (*log.Logger, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	lg := log.New()
	lg.SetOutputs(log.Output{
		Name:      "t",
		Writer:    buf,
		Levels:    level.Default,
		Layouts:   l,
		TextStyle: text,
	})
	return lg, buf
}

type codedError struct{ Code int }

func (e codedError) Error() string { return fmt.Sprintf("code %d", e.Code) }
func (e codedError) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]int{"code": e.Code})
}

type pointerError struct{ msg string }

func (e *pointerError) Error() string { return e.msg }

// An error logged as a field is its message, not an empty object.
func TestJSONErrorField(t *testing.T) {
	lg, buf := edgeLogger(trit.False, layout.None)
	var nilErr *pointerError

	slog.New(lg.Handler()).Error("failed",
		"err", errors.New("connection \"refused\""),
		"wrapped", fmt.Errorf("read: %w", errors.New("eof")),
		"coded", codedError{Code: 7},
		"nilptr", error(nilErr),
	)

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, buf.String())
	}
	if got["err"] != `connection "refused"` {
		t.Errorf("err = %#v", got["err"])
	}
	if got["wrapped"] != "read: eof" {
		t.Errorf("wrapped = %#v", got["wrapped"])
	}
	if m, ok := got["coded"].(map[string]any); !ok || m["code"] != float64(7) {
		t.Errorf("an error that marshals itself is written its own way, got %#v", got["coded"])
	}
	if got["nilptr"] != "<nil>" {
		t.Errorf("nilptr = %#v", got["nilptr"])
	}
}

// A field of a text record stays one key=value pair on one line.
func TestTextFieldsAreQuotedWhenNeeded(t *testing.T) {
	lg, buf := edgeLogger(trit.True, layout.None)
	lg.EditOutputs(log.Output{Name: "t", TimestampFormat: "-"})

	slog.New(lg.Handler()).Info("m",
		"plain", "value",
		"words", "two words",
		"forged", "x\n2026/01/01 00:00:00 ERROR forged=1",
		"eq", "a=b",
		"quote", `say "hi"`,
		"empty", "",
		"err", errors.New("no route to host"),
		"n", 42,
		"ok", true,
		"d", 1500*time.Millisecond,
		"path", "/var/log/app.log",
		"uk", "привіт",
		"nbsp", "a\u00a0b",
		"bad", "a\xffb",
		"a key", 1,
	)

	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("the record is not one line:\n%s", out)
	}
	for _, want := range []string{
		" plain=value", ` words="two words"`, ` forged="x\n2026/01/01 00:00:00 ERROR forged=1"`,
		` eq="a=b"`, ` quote="say \"hi\""`, ` empty=""`, ` err="no route to host"`, " n=42", " ok=true",
		" d=1.5s", " path=/var/log/app.log", " uk=привіт", ` nbsp="a\u00a0b"`, ` bad="a\xffb"`, ` "a key"=1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// Outputs are written, and listed, in the order they were set.
func TestOutputsKeepTheirOrder(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	names := []string{"h", "b", "z", "a", "m", "c", "y", "d"}

	outputs := make([]log.Output, len(names))
	for i, name := range names {
		outputs[i] = log.Output{Name: name, Writer: writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			seen = append(seen, name)
			mu.Unlock()
			return len(p), nil
		}), Levels: level.Default, Layouts: layout.None}
	}

	lg := log.New()
	if err := lg.SetOutputs(outputs...); err != nil {
		t.Fatal(err)
	}

	listed := func() string {
		var b strings.Builder
		for _, o := range lg.Outputs() {
			b.WriteString(o.Name)
		}
		return b.String()
	}

	for i := 0; i < 20; i++ {
		seen = seen[:0]
		lg.Info("x")
		if got := strings.Join(seen, ""); got != "hbzamcyd" {
			t.Fatalf("written in order %q", got)
		}
		if got := listed(); got != "hbzamcyd" {
			t.Fatalf("listed in order %q", got)
		}
	}

	// Editing keeps the place, deleting closes the gap.
	if err := lg.EditOutputs(log.Output{Name: "z", Space: "_"}); err != nil {
		t.Fatal(err)
	}
	lg.DeleteOutputs("b", "y", "nope")
	seen = seen[:0]
	lg.Info("x")
	if got := strings.Join(seen, ""); got != "hzamcd" {
		t.Errorf("after edit and delete written in order %q", got)
	}
	if got := listed(); got != "hzamcd" {
		t.Errorf("after edit and delete listed in order %q", got)
	}
	if o := lg.Outputs("z"); len(o) != 1 || o[0].Space != "_" {
		t.Errorf("edit lost: %+v", o)
	}

	// A copy has the same outputs in the same order.
	var b strings.Builder
	for _, o := range lg.Copy().Outputs() {
		b.WriteString(o.Name)
	}
	if b.String() != "hzamcd" {
		t.Errorf("copy listed in order %q", b.String())
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type countingStringer struct{ n *int }

func (c countingStringer) String() string { *c.n++; return "s" }

// A message nobody takes is not formatted at all.
func TestDisabledLevelIsNotFormatted(t *testing.T) {
	buf := &bytes.Buffer{}
	lg := log.New()
	lg.SetOutputs(log.Output{Name: "t", Writer: buf, Levels: level.Error, Layouts: layout.None})

	n := 0
	arg := countingStringer{&n}
	lg.Debug(arg)
	lg.Debugf("%v", arg)
	lg.Debugln(arg)
	lg.Trace(arg)
	lg.Info(arg)
	lg.Infof("%v", arg)
	lg.Warnln(arg)
	if n != 0 || buf.Len() != 0 {
		t.Fatalf("formatted %d times, wrote %q", n, buf.String())
	}

	lg.Error(arg)
	lg.Errorf("%v", arg)
	lg.Errorln(arg)
	if n != 3 || strings.Count(buf.String(), "\n") != 3 {
		t.Fatalf("formatted %d times, wrote %q", n, buf.String())
	}

	// The gate follows the configuration.
	lg.EditOutputs(log.Output{Name: "t", Levels: level.Debug})
	buf.Reset()
	lg.Debug("now")
	lg.Error("gone")
	if !strings.Contains(buf.String(), "now") || strings.Contains(buf.String(), "gone") {
		t.Errorf("after edit: %q", buf.String())
	}
	lg.EditOutputs(log.Output{Name: "t", Enabled: trit.False})
	buf.Reset()
	lg.Debug("off")
	if buf.Len() != 0 {
		t.Errorf("a disabled output wrote %q", buf.String())
	}

	// A writer given for one call is written to whatever the outputs take.
	var extra bytes.Buffer
	lg.Fdebug(&extra, "direct")
	if !strings.Contains(extra.String(), "direct") {
		t.Errorf("Fdebug wrote %q", extra.String())
	}
}

//go:noinline
func logFromHere(lg *log.Logger) int {
	_, _, line, _ := runtime.Caller(0)
	lg.Info("deep")
	return line + 1
}

func logInlined(lg *log.Logger) { lg.Warn("inl") }

func wrapper(lg *log.Logger, msg string) { lg.Error(msg) }

// The call site is found the same way on the first call and on every later
// one, from any number of goroutines, for plain, inlined and wrapped calls.
func TestCallSiteIsStable(t *testing.T) {
	lg, buf := edgeLogger(trit.True, layout.ShortFilePath|layout.FuncName|layout.LineNumber)

	for i := 0; i < 3; i++ {
		buf.Reset()
		line := logFromHere(lg)
		want := fmt.Sprintf("edge_test.go:%d logFromHere deep", line)
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("pass %d: want %q in %q", i, want, buf.String())
		}

		buf.Reset()
		logInlined(lg)
		if !strings.Contains(buf.String(), " logInlined inl") {
			t.Fatalf("pass %d: inlined call reported as %q", i, buf.String())
		}

		buf.Reset()
		wrapper(lg, "direct")
		if !strings.Contains(buf.String(), " wrapper direct") {
			t.Fatalf("pass %d: %q", i, buf.String())
		}

		lg.SetSkipStackFrames(1)
		buf.Reset()
		_, _, here, _ := runtime.Caller(0)
		wrapper(lg, "skipped")
		lg.SetSkipStackFrames(0)
		want = fmt.Sprintf("edge_test.go:%d TestCallSiteIsStable skipped", here+1)
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("pass %d: want %q in %q", i, want, buf.String())
		}

		// The package-level functions are the logger's own frames too.
		old := log.Log()
		log.SetDefault(lg)
		buf.Reset()
		log.Info("pkg")
		log.SetDefault(old)
		if !strings.Contains(buf.String(), " TestCallSiteIsStable pkg") {
			t.Fatalf("pass %d: %q", i, buf.String())
		}
	}

	// More frames to skip than there are: no frame, and no panic.
	lg.SetSkipStackFrames(32)
	buf.Reset()
	lg.Info("far")
	lg.SetSkipStackFrames(0)
	if !strings.Contains(buf.String(), "far") {
		t.Errorf("record lost: %q", buf.String())
	}

	sink := log.New()
	sink.SetOutputs(log.Output{Name: "t", Writer: writerFunc(func(p []byte) (int, error) {
		if !bytes.Contains(p, []byte(" logFromHere deep")) {
			t.Errorf("wrong call site: %s", p)
		}
		return len(p), nil
	}), Levels: level.Default})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				logFromHere(sink)
			}
		}()
	}
	wg.Wait()
}

func slogInlined(s *slog.Logger) { s.Info("from slog") }

// A record of log/slog carries its own call site.
func TestSlogCallSite(t *testing.T) {
	lg, buf := edgeLogger(trit.True, layout.ShortFilePath|layout.FuncName|layout.LineNumber)
	s := slog.New(lg.Handler())

	for i := 0; i < 2; i++ {
		buf.Reset()
		_, _, line, _ := runtime.Caller(0)
		s.Info("here")
		want := fmt.Sprintf("edge_test.go:%d TestSlogCallSite here", line+1)
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("want %q in %q", want, buf.String())
		}

		buf.Reset()
		slogInlined(s)
		if !strings.Contains(buf.String(), " slogInlined from slog") {
			t.Fatalf("inlined slog call reported as %q", buf.String())
		}
	}

	// A record without a call site is written without one.
	buf.Reset()
	r := slog.NewRecord(time.Time{}, slog.LevelInfo, "bare", 0)
	if err := lg.Handler().Handle(nil, r); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "bare") {
		t.Errorf("record lost: %q", buf.String())
	}
}

// One huge record does not stop the next ones from being right.
func TestHugeRecord(t *testing.T) {
	lg, buf := edgeLogger(trit.True, layout.None)
	huge := strings.Repeat("x", 1<<20)

	lg.Info(huge)
	if buf.Len() < len(huge) {
		t.Fatalf("huge record cut to %d bytes", buf.Len())
	}
	buf.Reset()
	lg.Info("small")
	if !strings.HasSuffix(buf.String(), "small\n") || buf.Len() > 100 {
		t.Errorf("after a huge record: %q", buf.String())
	}
}

// The slice passed to SetOutputs stays the caller's: changing it afterwards
// does not reach the logger.
func TestSetOutputsCopiesItsArguments(t *testing.T) {
	var first, second, edited, stray bytes.Buffer
	out := []log.Output{
		{Name: "file", Writer: &first, Layouts: layout.None},
		{Name: "extra", Writer: &second, Layouts: layout.None},
	}
	lg := log.New()
	if err := lg.SetOutputs(out...); err != nil {
		t.Fatal(err)
	}
	out[0].Name = "backup"
	out[1].Writer = &stray

	if err := lg.EditOutputs(log.Output{Name: "file", Writer: &edited}); err != nil {
		t.Fatal(err)
	}
	lg.Info("ok")
	if !strings.Contains(edited.String(), "ok") || !strings.Contains(second.String(), "ok") {
		t.Fatalf("edited %q, second %q", edited.String(), second.String())
	}
	if first.Len() != 0 || stray.Len() != 0 {
		t.Fatalf("first %q, stray %q", first.String(), stray.String())
	}
	var names []string
	for _, o := range lg.Outputs() {
		names = append(names, o.Name)
	}
	if got := strings.Join(names, ","); got != "file,extra" {
		t.Fatalf("outputs %q", got)
	}
	lg.DeleteOutputs("file")
	if left := lg.Outputs(); len(left) != 1 || left[0].Name != "extra" {
		t.Fatalf("left %v", left)
	}
}
