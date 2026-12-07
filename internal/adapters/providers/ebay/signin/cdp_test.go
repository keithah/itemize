package signin

import (
	"bufio"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedConn returns a connection whose peer reads one request and then
// writes chunks exactly as given, one Write each.
func scriptedConn(t *testing.T, chunks ...string) (conn *cdpConn, request *string) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	request = new(string)
	go func() {
		*request, _ = bufio.NewReader(inR).ReadString(0)
		for _, chunk := range chunks {
			if _, err := io.WriteString(outW, chunk); err != nil {
				return
			}
		}
	}()
	conn = newCDPConn(inW, outR)
	t.Cleanup(conn.close)
	return conn, request
}

type named struct {
	Name string `json:"name"`
}

func TestCDPConn_Framing(t *testing.T) {
	for name, chunks := range map[string][]string{
		"one message":               {"{\"id\":1,\"result\":{\"name\":\"x\"}}\x00"},
		"split message":             {"{\"id\":1,\"res", "ult\":{\"name\":", "\"x\"}}", "\x00"},
		"several messages per read": {"{\"method\":\"Some.event\",\"params\":{}}\x00{\"id\":7,\"result\":{\"name\":\"stale\"}}\x00{\"id\":1,\"result\":{\"name\":\"x\"}}\x00{\"method\":\"Later.event\"}\x00"},
		"boundary inside a read":    {"{\"method\":\"Some.event\"}\x00{\"id\":1,", "\"result\":{\"name\":\"x\"}}\x00"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, request := scriptedConn(t, chunks...)
				var got named
				require.NoError(t, conn.call(t.Context(), "Some.method", &got))
				assert.Equal(t, "x", got.Name)
				assert.Equal(t, "{\"id\":1,\"method\":\"Some.method\"}\x00", *request)
			})
		})
	}
}

func TestCDPConn_ErrorsOmitMessageContent(t *testing.T) {
	for name, chunk := range map[string]string{
		"error reply":  "{\"id\":1,\"error\":{\"code\":-32601,\"message\":\"SECRET\"}}\x00",
		"wrong result": "{\"id\":1,\"result\":{\"name\":[\"SECRET\"]}}\x00",
		"not JSON":     "SECRET\x00",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, _ := scriptedConn(t, chunk)
				var got named
				err := conn.call(t.Context(), "Some.method", &got)
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "SECRET")
			})
		})
	}
}

func TestCDPConn_NoReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, _ := scriptedConn(t)
		start := time.Now()
		require.ErrorIs(t, conn.call(t.Context(), "Some.method", nil), errUnresponsive)
		assert.Equal(t, callTimeout, time.Since(start))
	})
}
