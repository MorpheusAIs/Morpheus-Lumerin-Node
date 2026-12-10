package nearai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

const (
	streamDone = "[DONE]"

	// maxCapturedBody caps the bytes of a response kept for its receipt.
	maxCapturedBody = 32 << 20
)

var errStreamRecord = errors.New("nearai: a stream event is not a JSON object")

// wireCapture keeps the bytes of a streamed response exactly as they arrived,
// below decryption, because the receipt is signed over them. It stops keeping
// them past maxCapturedBody but never stops the stream.
type wireCapture struct {
	src      io.ReadCloser
	buf      bytes.Buffer
	overflow bool
	eof      bool // NEAR ended the response; nothing more will arrive
}

func (c *wireCapture) Read(p []byte) (int, error) {
	n, err := c.src.Read(p)
	if n > 0 && !c.overflow {
		if c.buf.Len()+n > maxCapturedBody {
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
// The decryptor gives one line "data: <JSON object>" per event, and at the end
// "data: [DONE]". NEAR puts usage on every chunk, and both nodes take a chunk
// with usage for the last one, so usage is removed from every chunk that has
// choices. The usage-only chunk, with empty choices, keeps it.
type streamBody struct {
	src io.ReadCloser // the decrypted stream; closing it closes NEAR's body
	in  *bufio.Reader

	out []byte // rewritten bytes not handed out yet
	err error  // what Read returns once out is empty

	completionID string
}

func newStreamBody(decrypted io.ReadCloser) *streamBody {
	return &streamBody{src: decrypted, in: bufio.NewReader(decrypted)}
}

func (b *streamBody) Read(p []byte) (int, error) {
	for len(b.out) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		b.out, b.err = b.next()
	}
	n := copy(p, b.out)
	b.out = b.out[n:]
	return n, nil
}

func (b *streamBody) Close() error {
	return b.src.Close()
}

// next returns the next line, rewritten, and with it the error that ends the
// stream after that line, if any.
func (b *streamBody) next() ([]byte, error) {
	line, err := b.in.ReadBytes('\n')
	if err != nil && err != io.EOF {
		return nil, bodyError("reading the response stream", err)
	}
	payload, isData := bytes.CutPrefix(bytes.TrimRight(line, "\n"), []byte("data: "))
	if !isData || string(payload) == streamDone {
		return line, err
	}
	chunk, rewriteErr := b.rewriteChunk(payload)
	if rewriteErr != nil {
		return nil, rewriteErr
	}
	return append(append([]byte("data: "), chunk...), '\n'), err
}

// rewriteChunk removes usage from a chunk that has choices. Every other field
// is kept as it came, "object" included: the node recognises a chunk by it.
func (b *streamBody) rewriteChunk(payload []byte) ([]byte, error) {
	var chunk map[string]json.RawMessage
	if err := json.Unmarshal(payload, &chunk); err != nil || chunk == nil {
		return nil, errStreamRecord
	}
	if b.completionID == "" {
		b.completionID = completionID(payload)
	}

	var choices []json.RawMessage
	if json.Unmarshal(chunk["choices"], &choices) == nil && len(choices) > 0 {
		delete(chunk, "usage")
	}
	return json.Marshal(chunk)
}
