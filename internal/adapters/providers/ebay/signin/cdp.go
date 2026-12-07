package signin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// callTimeout bounds one request. The first one also waits for the browser to
// start.
const callTimeout = 30 * time.Second

var (
	errDisconnected = errors.New("the browser closed its connection")
	errUnresponsive = errors.New("the browser did not respond; setup needs Google Chrome, Microsoft Edge, or Chromium")
)

// cdpConn speaks the Chrome DevTools Protocol over a pair of pipes: JSON
// messages, each ended by a NUL byte. It is for one caller at a time. Its
// errors never contain message content, which can hold cookies.
type cdpConn struct {
	in         io.WriteCloser
	out        io.ReadCloser
	lastID     int
	replies    chan cdpReply // closed when the browser disconnects
	quit       chan struct{}
	readerDone chan struct{}
}

type cdpReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

func newCDPConn(in io.WriteCloser, out io.ReadCloser) *cdpConn {
	c := &cdpConn{
		in: in, out: out,
		replies:    make(chan cdpReply),
		quit:       make(chan struct{}),
		readerDone: make(chan struct{}),
	}
	go c.read()
	return c
}

func (c *cdpConn) read() {
	defer close(c.readerDone)
	defer close(c.replies)
	r := bufio.NewReader(c.out)
	for {
		msg, err := r.ReadBytes(0)
		if err != nil {
			return
		}
		var reply cdpReply
		if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &reply) != nil {
			return
		}
		if reply.ID == 0 {
			continue // an event, not a reply
		}
		select {
		case c.replies <- reply:
		case <-c.quit:
			return
		}
	}
}

// call sends a request without parameters and decodes the reply into result,
// which may be nil.
func (c *cdpConn) call(ctx context.Context, method string, result any) error {
	c.lastID++
	msg, err := json.Marshal(struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
	}{c.lastID, method})
	if err != nil {
		return fmt.Errorf("encode %s: %w", method, err)
	}
	// Requests are far smaller than a pipe's buffer, so this does not block.
	if _, err := c.in.Write(append(msg, 0)); err != nil {
		return errDisconnected
	}

	timeout := time.NewTimer(callTimeout)
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return errUnresponsive
		case reply, ok := <-c.replies:
			switch {
			case !ok:
				return errDisconnected
			case reply.ID != c.lastID:
				continue // the late reply to an abandoned request
			case reply.Error != nil:
				return fmt.Errorf("the browser rejected %s (code %d)", method, reply.Error.Code)
			case result != nil && json.Unmarshal(reply.Result, result) != nil:
				return fmt.Errorf("the browser's reply to %s has an unexpected form", method)
			}
			return nil
		}
	}
}

// close releases the pipes and waits for the reader to end.
func (c *cdpConn) close() {
	close(c.quit)
	_ = c.in.Close()
	_ = c.out.Close()
	<-c.readerDone
}
