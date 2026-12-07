package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// callTimeout bounds one request to the browser.
const callTimeout = 60 * time.Second

var (
	errDisconnected = errors.New("the best buy browser window was closed")
	errCall         = errors.New("the browser could not carry out a request")
)

// conn speaks the Chrome DevTools Protocol over a pair of pipes: JSON messages,
// each ended by a NUL byte. It is for one caller at a time. Its errors never
// contain message content, which can hold cookies.
type conn struct {
	in         io.WriteCloser
	out        io.ReadCloser
	lastID     int
	replies    chan reply // closed when the browser disconnects
	quit       chan struct{}
	readerDone chan struct{}
}

type reply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func newConn(in io.WriteCloser, out io.ReadCloser) *conn {
	c := &conn{in: in, out: out, replies: make(chan reply), quit: make(chan struct{}), readerDone: make(chan struct{})}
	go c.read()
	return c
}

func (c *conn) read() {
	defer close(c.readerDone)
	defer close(c.replies)
	r := bufio.NewReader(c.out)
	for {
		msg, err := r.ReadBytes(0)
		if err != nil {
			return
		}
		var m reply
		if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &m) != nil {
			return
		}
		if m.ID == 0 {
			continue // an event, not a reply
		}
		select {
		case c.replies <- m:
		case <-c.quit:
			return
		}
	}
}

// call sends a request and decodes the reply into result, which may be nil. An
// empty session addresses the browser itself.
func (c *conn) call(ctx context.Context, session, method string, params, result any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.lastID++
	msg, err := json.Marshal(struct {
		ID      int    `json:"id"`
		Session string `json:"sessionId,omitempty"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{c.lastID, session, method, params})
	if err != nil {
		return errCall
	}
	// A browser that hangs stops reading, so the write can block too.
	written := make(chan error, 1)
	go func() {
		_, err := c.in.Write(append(msg, 0))
		written <- err
	}()
	sent := false
	defer func() {
		if sent {
			return
		}
		select {
		case <-written:
		default:
			_ = c.in.Close() // ends the write; a partial message cannot be followed by another
		}
	}()
	timeout := time.NewTimer(callTimeout)
	defer timeout.Stop()
	for {
		select {
		case err := <-written:
			if err != nil {
				return errDisconnected
			}
			sent = true
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return errCall
		case m, ok := <-c.replies:
			switch {
			case !ok:
				return errDisconnected
			case m.ID != c.lastID:
				continue // the late reply to an abandoned request
			}
			sent = true // or there would be no reply
			switch {
			case m.Error != nil:
				return errCall
			case result != nil && json.Unmarshal(m.Result, result) != nil:
				return errCall
			}
			return nil
		}
	}
}

// close releases the pipes and waits for the reader to end.
func (c *conn) close() {
	close(c.quit)
	_ = c.in.Close()
	_ = c.out.Close()
	<-c.readerDone
}
