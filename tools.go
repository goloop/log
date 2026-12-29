package log

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goloop/log/v2/level"
)

// reservedJSONKeys are the built-in object keys; a structured (slog) attribute
// with one of these keys is namespaced under "fields." so the JSON object never
// carries two identical keys, which would be ambiguous.
var reservedJSONKeys = map[string]bool{
	"prefix": true, "level": true, "timestamp": true, "message": true,
	"filePath": true, "lineNumber": true, "funcName": true, "funcAddress": true,
}

// The bufPool recycles the byte buffers used to assemble a single log
// message, keeping the hot path allocation-free across calls.
var bufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// The emptyFrame is a shared, read-only zero frame used when no output
// requests stack-frame information, so the builders never see a nil sf.
var emptyFrame = &stackFrame{}

// The stackFrame contains the top-level trace information
// where the logging method was called.
type stackFrame struct {
	FileLine    int     // line number
	FuncName    string  // function name
	FuncAddress uintptr // address of the function
	FilePath    string  // file path
}

// logPackage is the import path of this package. Frames whose function
// belongs to it are part of the logger's own call chain and are skipped
// when locating the caller's stack frame.
const logPackage = "github.com/goloop/log/v2"

// The pcPool recycles the program-counter buffers used while locating the
// call site, keeping captureFrame off the allocation path.
var pcPool = sync.Pool{New: func() any {
	pcs := make([]uintptr, 64)
	return &pcs
}}

// A pcFrame is one function a program counter stands for. A counter stands
// for more than one when calls were inlined at that point.
type pcFrame struct {
	inLog   bool        // the function belongs to this package
	runtime bool        // the function is runtime.Callers
	frame   *stackFrame // shared and read-only
}

// The pcFrames remembers what each program counter stands for. Resolving a
// counter is the costly part of finding the call site, and a program has a
// fixed set of places that log, so each is resolved once.
var (
	pcFrames     sync.Map // uintptr -> []pcFrame
	pcFramesSize atomic.Int32
)

// The maxPCFrames bounds pcFrames. Counters past it are resolved on every
// call, as all of them were before.
const maxPCFrames = 4096

// The resolvePC returns the functions pc stands for, innermost first.
func resolvePC(pc uintptr) []pcFrame {
	if v, ok := pcFrames.Load(pc); ok {
		return v.([]pcFrame)
	}

	var list []pcFrame
	frames := runtime.CallersFrames([]uintptr{pc})
	for {
		f, more := frames.Next()
		if f.Function != "" || f.PC != 0 {
			list = append(list, pcFrame{
				inLog:   inLogPackage(f.Function),
				runtime: f.Function == "runtime.Callers",
				frame:   frameOf(f),
			})
		}
		if !more {
			break
		}
	}

	if pcFramesSize.Load() < maxPCFrames {
		if _, loaded := pcFrames.LoadOrStore(pc, list); !loaded {
			pcFramesSize.Add(1)
		}
	}

	return list
}

// The captureFrame returns the first stack frame outside this package - the
// code that called into the logger - skipping skip additional frames for
// user wrapper layers. The boolean result is false when no such frame can be
// found. Unlike a fixed skip count it is immune to changes in the depth of
// the logger's internal call chain.
//
// The returned frame is shared: it must not be changed.
func captureFrame(skip int) (*stackFrame, bool) {
	pcsp := pcPool.Get().(*[]uintptr)
	defer pcPool.Put(pcsp)
	pcs := *pcsp

	// Nothing is skipped here: every counter is then a plain one that can
	// be resolved by itself. runtime.Callers and this function are stepped
	// over below like the rest of the logger's own frames.
	n := runtime.Callers(0, pcs)

	insideLog := true
	for _, pc := range pcs[:n] {
		for _, f := range resolvePC(pc) {
			// Skip the logger's own frames (echo, emit, the level methods
			// and the package-level wrappers) until the first caller frame.
			if insideLog {
				if f.inLog || f.runtime {
					continue
				}
				insideLog = false
			}

			// Then skip the requested number of user wrapper frames.
			if skip > 0 {
				skip--
				continue
			}

			return f.frame, true
		}
	}

	return emptyFrame, false
}

// The inLogPackage reports whether fn is a function declared in this package
// (e.g. "github.com/goloop/log/v2.(*Logger).Info"), as opposed to a caller,
// a subpackage (".../v2/level.…") or the external test package
// (".../v2_test.…").
func inLogPackage(fn string) bool {
	return len(fn) > len(logPackage) &&
		fn[:len(logPackage)] == logPackage &&
		fn[len(logPackage)] == '.'
}

// The frameOf converts a runtime.Frame into a stackFrame with a short
// function name.
func frameOf(f runtime.Frame) *stackFrame {
	sf := &stackFrame{
		FileLine:    f.Line,
		FuncName:    f.Function,
		FuncAddress: f.Entry,
		FilePath:    f.File,
	}
	if i := strings.LastIndexByte(sf.FuncName, '.'); i >= 0 {
		sf.FuncName = sf.FuncName[i+1:]
	}

	return sf
}

// The frameFromPC builds a stackFrame from a single program counter, as a
// log/slog record carries it. The boolean result is false when pc does not
// map to a known function, in which case the returned frame is empty.
//
// A counter that stands for inlined calls is the innermost of them, which is
// the function that made the call.
func frameFromPC(pc uintptr) (*stackFrame, bool) {
	list := resolvePC(pc)
	if len(list) == 0 || list[0].frame.FuncName == "" && list[0].frame.FilePath == "" {
		return emptyFrame, false
	}

	return list[0].frame, true
}

// The cutFilePath keeps the last n sections of the path. It walks the
// string from the end counting separators, so no intermediate slice is
// allocated. The path is returned unchanged when it has n or fewer
// sections (i.e. n or fewer separators).
func cutFilePath(n int, path string) string {
	count, cut := 0, -1
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] != '/' {
			continue
		}

		count++
		if count == n {
			cut = i // start of the last n sections
		} else if count > n {
			return ".../" + path[cut+1:]
		}
	}

	return path
}

// The appendText writes a text-style message into buf: the header
// (prefix, timestamp, level, and the requested file/function/line layout)
// followed by the pre-rendered body.
func appendText(
	buf *bytes.Buffer,
	p string,
	l level.Level,
	t time.Time,
	o *Output,
	sf *stackFrame,
	kind emitKind,
	body string,
	fields []logField,
) {
	// Logger prefix.
	if p != "" {
		buf.WriteString(p)
		buf.WriteString(o.Space)
	}

	// Timestamp.
	if !t.IsZero() {
		buf.Write(t.AppendFormat(buf.AvailableBuffer(), o.TimestampFormat))
		buf.WriteString(o.Space)
	}

	// Level name.
	labels := level.Labels
	if o.WithColor.IsTrue() && runtime.GOOS != "windows" {
		labels = level.ColorLabels
	}

	if v, ok := labels[l]; ok {
		if o.LevelFormat == "%s" { // common case: no formatting needed
			buf.WriteString(v)
		} else {
			fmt.Fprintf(buf, o.LevelFormat, v)
		}
		buf.WriteString(o.Space)
	}

	// Read the layout bits once instead of decoding the mask repeatedly.
	hasFile := o.Layouts.FilePath()
	hasLine := o.Layouts.LineNumber()
	hasFunc := o.Layouts.FuncName()
	hasAddr := o.Layouts.FuncAddress()

	// File path.
	// The FullPath takes precedence over ShortPath.
	if hasFile {
		if o.Layouts.FullFilePath() {
			buf.WriteString(sf.FilePath)
		} else {
			buf.WriteString(cutFilePath(shortPathSections, sf.FilePath))
		}

		if hasLine {
			buf.WriteByte(':')
			buf.WriteString(strconv.Itoa(sf.FileLine))
		}

		buf.WriteString(o.Space)
	}

	// Line number.
	if hasLine && !hasFile {
		buf.WriteString(strconv.Itoa(sf.FileLine))
		buf.WriteString(o.Space)
	}

	// Function name.
	if hasFunc {
		buf.WriteString(sf.FuncName)
		if hasAddr {
			buf.WriteByte(':')
			writeHex(buf, sf.FuncAddress)
		}
		buf.WriteString(o.Space)
	}

	// Function address.
	if hasAddr && !hasFunc {
		writeHex(buf, sf.FuncAddress)
		buf.WriteString(o.Space)
	}

	// Append the pre-rendered message body. Any trailing newline is stripped
	// here and re-added after the fields, so every record - not just the
	// println kind - ends with exactly one newline. A logger must delimit its
	// timestamped records like the standard log package, never glue them.
	body = strings.TrimSuffix(body, "\n")
	buf.WriteString(body)

	// Structured fields (from the slog bridge) as space-separated key=value.
	for i := range fields {
		buf.WriteByte(' ')
		writeTextString(buf, fields[i].key)
		buf.WriteByte('=')
		writeValue(buf, fields[i].val)
	}

	// Terminate every record with a single trailing newline.
	buf.WriteByte('\n')
}

// The writeValue writes v in its textual form (mirroring fmt's default
// formatting) for a key=value structured field in text output.
func writeValue(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case string:
		writeTextString(buf, x)
	case nil:
		buf.WriteString("<nil>")
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32,
		uint64, uintptr, float32, float64, time.Duration:
		fmt.Fprint(buf, x) // never needs quoting
	default:
		writeTextString(buf, fmt.Sprint(x))
	}
}

// The writeTextString writes a key or a value of a key=value field. It is
// written as it is unless that would make the pair ambiguous or break the
// line: an empty string, and one with a space, an equals sign, a quote or a
// character that is not printable, is written quoted, as strconv.Quote does.
func writeTextString(buf *bytes.Buffer, s string) {
	if needsQuoting(s) {
		buf.Write(strconv.AppendQuote(buf.AvailableBuffer(), s))
		return
	}
	buf.WriteString(s)
}

// The needsQuoting reports whether s cannot stand unquoted in a key=value
// field.
func needsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c <= ' ' || c == '=' || c == '"' || c == 0x7f {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
		i += size
	}
	return false
}

// The writeHex writes v as a "0x"-prefixed lowercase hexadecimal number,
// matching the %#x verb without allocating an intermediate string.
func writeHex(buf *bytes.Buffer, v uintptr) {
	buf.WriteString("0x")
	buf.WriteString(strconv.FormatUint(uint64(v), 16))
}

// The appendObject writes a JSON-style message into buf. On a marshal
// failure it falls back to a minimal text line so the message is never
// silently lost.
func appendObject(
	buf *bytes.Buffer,
	p string,
	l level.Level,
	t time.Time,
	o *Output,
	sf *stackFrame,
	kind emitKind,
	body string,
	fields []logField,
) {
	// Output object.
	// A general structure for outputting a log in JSON format.
	obj := struct {
		Prefix      string `json:"prefix,omitempty"`
		Level       string `json:"level,omitempty"`
		Timestamp   string `json:"timestamp,omitempty"`
		Message     string `json:"message,omitempty"`
		FilePath    string `json:"filePath,omitempty"`
		LineNumber  int    `json:"lineNumber,omitempty"`
		FuncName    string `json:"funcName,omitempty"`
		FuncAddress string `json:"funcAddress,omitempty"`
	}{}

	// Logger prefix.
	if p != "" {
		obj.Prefix = p
	}

	// Timestamp.
	if !t.IsZero() {
		obj.Timestamp = t.Format(o.TimestampFormat)
	}

	// Level label.
	if v, ok := level.Labels[l]; ok {
		obj.Level = v
	}

	// File path, full path only.
	if o.Layouts.FilePath() {
		obj.FilePath = sf.FilePath
	}

	// Function name.
	if o.Layouts.FuncName() {
		obj.FuncName = sf.FuncName
	}

	// Function address.
	if o.Layouts.FuncAddress() {
		obj.FuncAddress = fmt.Sprintf("%#x", sf.FuncAddress)
	}

	// Line number.
	if o.Layouts.LineNumber() {
		obj.LineNumber = sf.FileLine
	}

	// The pre-rendered body already carries the operand separators. For the
	// println kind it ends with a newline that the JSON message field does
	// not need, so it is trimmed.
	if kind == kindPrintln {
		obj.Message = strings.TrimSuffix(body, "\n")
	} else {
		obj.Message = body
	}

	// Marshal object to JSON straight into the buffer. If marshalling ever
	// fails, fall back to a minimal text line (timestamp, level, message)
	// rather than dropping the log entry.
	data, err := json.Marshal(obj)
	if err != nil {
		buf.WriteString(obj.Timestamp)
		buf.WriteByte(' ')
		if obj.Level != "" {
			buf.WriteString(obj.Level)
			buf.WriteByte(' ')
		}
		buf.WriteString(obj.Message)
	} else if len(fields) == 0 {
		buf.Write(data)
	} else {
		writeObjectWithFields(buf, data, fields)
	}

	// Every JSON record is one JSON Lines entry, terminated by exactly one
	// newline for all kinds (a glued "{...} {...}" is not valid JSONL). The
	// Space setting formats text-prefix blocks and has no place in JSON output.
	buf.WriteByte('\n')
}

// The writeObjectWithFields writes the marshalled object with the structured
// fields spliced in as typed JSON keys before the closing brace.
func writeObjectWithFields(buf *bytes.Buffer, data []byte, fields []logField) {
	if len(data) < 2 || data[len(data)-1] != '}' {
		buf.Write(data) // unexpected shape; emit as-is
		return
	}

	buf.Write(data[:len(data)-1]) // everything but the closing brace
	comma := len(data) > 2        // object already carries at least one field
	for i := range fields {
		if comma {
			buf.WriteByte(',')
		}
		comma = true

		key := fields[i].key
		if reservedJSONKeys[key] {
			// Avoid a duplicate key colliding with a built-in field; namespace
			// the structured attribute instead of silently shadowing.
			key = "fields." + key
		}
		writeJSONString(buf, key)
		buf.WriteByte(':')
		writeJSONValue(buf, fields[i].val)
	}
	buf.WriteByte('}')
}

// The writeJSONValue encodes v as a JSON value into buf. Common scalar types
// are written directly with strconv (no allocation); strings are escaped;
// any other type falls back to json.Marshal for correctness.
func writeJSONValue(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case string:
		writeJSONString(buf, x)
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case int:
		buf.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		buf.WriteString(strconv.FormatInt(x, 10))
	case time.Duration:
		buf.WriteString(strconv.FormatInt(int64(x), 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(x, 10))
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			buf.WriteString("null")
		} else {
			buf.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		}
	case error:
		// An error is its message, unless it says how to marshal itself.
		// Left to encoding/json, most errors come out as an empty object.
		if _, ok := x.(json.Marshaler); !ok {
			writeJSONString(buf, safeError(x))
			return
		}
		if vb, err := json.Marshal(v); err == nil {
			buf.Write(vb)
		} else {
			writeJSONString(buf, safeError(x))
		}
	default:
		if vb, err := json.Marshal(v); err == nil {
			buf.Write(vb)
		} else {
			buf.WriteString("null")
		}
	}
}

// The safeError returns the message of err. A nil pointer held in the error
// makes most Error methods panic; that is reported as a nil error.
func safeError(err error) (msg string) {
	defer func() {
		if recover() != nil {
			msg = "<nil>"
		}
	}()
	return err.Error()
}

// The writeJSONString writes s as a quoted, escaped JSON string into buf. The
// common no-escape case writes the whole string at once without allocating.
// Unlike encoding/json it does not HTML-escape '<', '>' and '&'; the result
// is still valid JSON.
func writeJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			if c < utf8.RuneSelf {
				i++
				continue
			}
			// Multibyte: validate the UTF-8 sequence. An invalid byte is
			// replaced with U+FFFD so the output is always a valid JSON string,
			// as encoding/json does; valid runes pass through unchanged.
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				if start < i {
					buf.WriteString(s[start:i])
				}
				buf.WriteString("�")
				i++
				start = i
				continue
			}
			i += size
			continue
		}
		if start < i {
			buf.WriteString(s[start:i])
		}
		switch c {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			const hex = "0123456789abcdef"
			buf.WriteString(`\u00`)
			buf.WriteByte(hex[c>>4])
			buf.WriteByte(hex[c&0xF])
		}
		i++
		start = i
	}
	if start < len(s) {
		buf.WriteString(s[start:])
	}
	buf.WriteByte('"')
}
