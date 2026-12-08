package nearai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

const (
	streamDone = "[DONE]"

	// maxStreamRecord caps one decrypted event. The adapter reads lines of at
	// most this size, so a longer event could not be delivered anyway.
	maxStreamRecord = 16 << 20

	// maxStreamWire caps one event as it arrives, before the SDK decrypts it.
	// The SDK holds a whole event in memory until its blank line, and an
	// encrypted event is larger than the one it decrypts to.
	maxStreamWire = 3 * maxStreamRecord

	// maxStreamTail caps what may arrive after [DONE], which the SDK reads to
	// the end of the stream and holds.
	maxStreamTail = 64 << 10
)

var (
	errStreamRecord  = errors.New("nearai: a stream event is not a JSON object")
	errStreamTooLong = errors.New("nearai: a stream event is larger than the adapter can read")
	errStreamWire    = errors.New("nearai: the response stream sends more than the SDK may hold")
)

// wireLimit stands between the Gateway's stream and the SDK, which holds a
// whole event until its blank line and, after [DONE], the whole rest of the
// stream. It fails the stream before either grows past its cap. The failure
// is not io.EOF, so the capture below stays incomplete and the receipt is
// counted as missing: a receipt checked over cut bytes would fail the model.
type wireLimit struct {
	src io.ReadCloser

	event   int    // bytes since the last blank line
	line    []byte // the start of the current line, enough to recognise [DONE]
	lineLen int    // bytes on the current line
	afterCR bool   // the last byte was a CR: an LF right after it ends the same line
	done    bool   // a [DONE] line has passed
	tail    int    // bytes since then
}

func (l *wireLimit) Read(p []byte) (int, error) {
	n, err := l.src.Read(p)
	for _, c := range p[:n] {
		if !l.count(c) {
			return 0, errStreamWire
		}
	}
	return n, err
}

func (l *wireLimit) Close() error {
	return l.src.Close()
}

// count follows one byte of the stream and is false once a cap is passed.
// Lines end as streamBody.readEvent ends them: LF, CRLF or a lone CR.
func (l *wireLimit) count(c byte) bool {
	if l.done {
		l.tail++
		return l.tail <= maxStreamTail
	}
	l.event++
	switch {
	case c == '\n' && l.afterCR:
		l.afterCR = false
	case c == '\n' || c == '\r':
		l.afterCR = c == '\r'
		switch {
		case l.lineLen == 0:
			l.event = 0
		case l.lineLen == len(l.line) && (string(l.line) == "data: "+streamDone || string(l.line) == "data:"+streamDone):
			l.done = true
		}
		l.line, l.lineLen = l.line[:0], 0
	default:
		l.afterCR = false
		if len(l.line) <= len("data: "+streamDone) {
			l.line = append(l.line, c)
		}
		l.lineLen++
	}
	return l.event <= maxStreamWire
}

// wireCapture keeps the bytes of a streamed response exactly as they arrived,
// below decryption, because the receipt is signed over them. It stops keeping
// them past MaxCapturedBody but never stops the stream.
type wireCapture struct {
	src      io.ReadCloser
	buf      bytes.Buffer
	overflow bool
	eof      bool // the Gateway ended the response; nothing more will arrive
}

func (c *wireCapture) Read(p []byte) (int, error) {
	n, err := c.src.Read(p)
	if n > 0 && !c.overflow {
		if c.buf.Len()+n > MaxCapturedBody {
			c.overflow = true
			c.buf = bytes.Buffer{}
		} else {
			c.buf.Write(p[:n])
		}
	}
	if err == io.EOF {
		c.eof = true
	}
	return n, err
}

func (c *wireCapture) Close() error {
	return c.src.Close()
}

// streamBody is the response body the adapter reads for a streamed completion.
// It re-frames the decrypted stream one event at a time so that what the
// adapter sees is always a line it can parse:
//
//   - NEAR puts usage on every chunk, and both nodes take a chunk with usage
//     for the last one, so usage is removed from every chunk that has choices.
//     The usage-only chunk, with empty choices, keeps it.
//   - The adapter copies a data line it cannot parse into its error text, which
//     is logged and sent on in the clear. So no data line is emitted that is
//     not one JSON object, apart from the closing [DONE], and nothing after it.
//
// It also notes, as the SDK's own client does, a stream that the Gateway ended
// with an error of its own or that mixes completions. Such a stream is passed
// on as it came, but its receipt is not checked: it would be over bytes the
// model never signed.
type streamBody struct {
	src    io.ReadCloser // the decrypted stream; closing it closes the Gateway's body
	in     *bufio.Reader
	skipLF bool // the last line ended in CR: an LF right after it is the same line end

	out []byte // rewritten bytes not handed out yet
	err error  // what Read returns once out is empty

	completionID   string
	upstreamFailed bool // an error event, or a chunk of another completion
	finish         func(completionID string, failed bool)
	finishOnce     sync.Once
}

// newStreamBody wraps a decrypted stream. finish is called exactly once, when
// the stream has ended or the body is closed, whichever comes first.
func newStreamBody(decrypted io.ReadCloser, finish func(completionID string, failed bool)) *streamBody {
	return &streamBody{src: decrypted, in: bufio.NewReader(decrypted), finish: finish}
}

func (b *streamBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(b.out) == 0 {
		if b.err != nil {
			if b.err == io.EOF {
				b.finished()
			}
			return 0, b.err
		}
		b.out, b.err = b.next()
	}
	n := copy(p, b.out)
	b.out = b.out[n:]
	return n, nil
}

// Close also settles the stream: the adapter stops reading at [DONE] and
// closes the body without ever seeing its end.
func (b *streamBody) Close() error {
	b.finished()
	return b.src.Close()
}

func (b *streamBody) finished() {
	b.finishOnce.Do(func() {
		b.finish(b.completionID, (b.err != nil && b.err != io.EOF) || b.upstreamFailed)
	})
}

// next returns the next event, rewritten, and with it the error that ends the
// stream after that event, if any.
func (b *streamBody) next() ([]byte, error) {
	lines, err := b.readEvent()
	if len(lines) == 0 {
		return nil, err
	}
	event, done, rewriteErr := b.rewrite(lines)
	if rewriteErr != nil {
		return nil, rewriteErr
	}
	if done {
		// Whatever follows [DONE] is not parsed by anyone and is not passed on.
		return event, io.EOF
	}
	return event, err
}

// readEvent returns the lines of the next event without their line ends. An
// event ends at an empty line; LF, CRLF and a lone CR each end a line. At the
// end of the stream an unterminated event is returned together with io.EOF.
func (b *streamBody) readEvent() ([][]byte, error) {
	var lines [][]byte
	var line []byte
	size := 0
	for {
		c, err := b.in.ReadByte()
		if err == io.EOF {
			if len(line) > 0 {
				lines = append(lines, line)
			}
			return lines, io.EOF
		}
		if err != nil {
			return nil, bodyError("reading the response stream", err)
		}

		if c == '\n' && b.skipLF {
			b.skipLF = false
			continue
		}
		b.skipLF = c == '\r'

		if c != '\n' && c != '\r' {
			if size++; size > maxStreamRecord {
				return nil, errStreamTooLong
			}
			line = append(line, c)
			continue
		}
		if len(line) > 0 {
			lines = append(lines, line)
			line = nil
			continue
		}
		if len(lines) > 0 {
			return lines, nil
		}
	}
}

// rewrite turns one event of the decrypted stream into what the adapter is
// given. done is true for the closing [DONE] event.
func (b *streamBody) rewrite(lines [][]byte) (event []byte, done bool, err error) {
	var data [][]byte
	lastData := -1
	for i, line := range lines {
		if value, ok := sseField(line, "data"); ok {
			data = append(data, value)
			lastData = i
		} else if value, ok := sseField(line, "event"); ok && string(value) == "error" {
			b.upstreamFailed = true
		}
	}
	payload := bytes.Join(data, []byte("\n"))

	var out bytes.Buffer
	if len(payload) == 0 {
		// Comments, control fields and an event whose data is empty, such as
		// a keep-alive: SSE dispatches no data for them and the adapter skips
		// them, so they go on without a data line.
		for _, line := range lines {
			if _, isData := sseField(line, "data"); !isData {
				out.Write(line)
				out.WriteByte('\n')
			}
		}
		out.WriteByte('\n')
		return out.Bytes(), false, nil
	}

	if string(payload) == streamDone {
		return []byte("data: " + streamDone + "\n\n"), true, nil
	}
	chunk, err := b.rewriteChunk(payload)
	if err != nil {
		return nil, false, err
	}

	// The event's data goes out as a single line, in the place of its last
	// data line; the adapter does not join an object spread over several.
	for i, line := range lines {
		switch _, isData := sseField(line, "data"); {
		case !isData:
			out.Write(line)
			out.WriteByte('\n')
		case i == lastData:
			out.WriteString("data: ")
			out.Write(chunk)
			out.WriteByte('\n')
		}
	}
	out.WriteByte('\n')
	return out.Bytes(), false, nil
}

// rewriteChunk removes usage from a chunk that has choices and returns the
// chunk as one line of JSON. Every other field is kept as it came, "object"
// included: the consumer node recognises a chunk by it.
func (b *streamBody) rewriteChunk(payload []byte) ([]byte, error) {
	var chunk map[string]json.RawMessage
	if err := json.Unmarshal(payload, &chunk); err != nil || chunk == nil {
		return nil, errStreamRecord
	}

	// The SDK's own client counts these as a failed stream, so they are
	// counted the same way here.
	var kind string
	if _, ok := chunk["error"]; ok || (json.Unmarshal(chunk["type"], &kind) == nil && kind == "error") {
		b.upstreamFailed = true
	}
	if raw, ok := chunk["id"]; ok {
		var id string
		switch {
		case json.Unmarshal(raw, &id) != nil || id == "":
			b.upstreamFailed = true
		case b.completionID == "":
			b.completionID = id
		case id != b.completionID:
			b.upstreamFailed = true
		}
	}

	var choices []json.RawMessage
	if json.Unmarshal(chunk["choices"], &choices) == nil && len(choices) > 0 {
		delete(chunk, "usage")
	}

	encoded, err := json.Marshal(chunk)
	if err != nil {
		return nil, errStreamRecord
	}
	return encoded, nil
}

// sseField returns the value of an SSE line of the named field.
func sseField(line []byte, name string) ([]byte, bool) {
	if string(line) == name {
		return nil, true
	}
	value, ok := bytes.CutPrefix(line, []byte(name+":"))
	if !ok {
		return nil, false
	}
	return bytes.TrimPrefix(value, []byte(" ")), true
}
