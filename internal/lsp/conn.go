package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ErrClosed is returned when the connection to the language server has closed.
var ErrClosed = errors.New("language server connection closed")

// ResponseError is a JSON-RPC error returned by the language server.
type ResponseError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("language server error %d: %s", e.Code, e.Message)
}

type message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *ResponseError   `json:"error,omitempty"`
}

type notificationHandler func(method string, params json.RawMessage)

// conn is a JSON-RPC 2.0 connection using LSP's Content-Length framing.
type conn struct {
	reader *bufio.Reader
	writer io.Writer

	writeMu sync.Mutex
	nextID  atomic.Int64

	pendingMu sync.Mutex
	pending   map[int64]chan *message
	closed    bool
	closeErr  error

	onNotification notificationHandler
	done           chan struct{}
}

func newConn(r io.Reader, w io.Writer, onNotification notificationHandler) *conn {
	return &conn{
		reader:         bufio.NewReader(r),
		writer:         w,
		pending:        make(map[int64]chan *message),
		onNotification: onNotification,
		done:           make(chan struct{}),
	}
}

// run reads messages until the stream ends. Server-initiated requests are
// answered with a null result; clangd only sends progress/capability requests.
func (c *conn) run() {
	var err error
	for {
		var msg *message
		msg, err = readMessage(c.reader)
		if err != nil {
			break
		}
		switch {
		case msg.Method != "" && msg.ID != nil:
			_ = c.write(&message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("null")})
		case msg.Method != "":
			if c.onNotification != nil {
				c.onNotification(msg.Method, msg.Params)
			}
		case msg.ID != nil:
			c.deliver(msg)
		}
	}
	c.shutdown(fmt.Errorf("%w: %v", ErrClosed, err))
}

func (c *conn) deliver(msg *message) {
	id, err := strconv.ParseInt(strings.Trim(string(*msg.ID), `"`), 10, 64)
	if err != nil {
		return
	}
	c.pendingMu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.pendingMu.Unlock()
	if ok {
		ch <- msg
	}
}

func (c *conn) shutdown(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	c.closeErr = err
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	close(c.done)
}

func (c *conn) closedError() error {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if c.closeErr != nil {
		return c.closeErr
	}
	return ErrClosed
}

// call sends a request and decodes the result into result (if non-nil).
func (c *conn) call(ctx context.Context, method string, params, result any) error {
	raw, err := c.callRaw(ctx, method, params)
	if err != nil {
		return err
	}
	if result == nil || len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, result)
}

func (c *conn) callRaw(ctx context.Context, method string, params any) (json.RawMessage, error) {
	paramBytes, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}

	id := c.nextID.Add(1)
	idRaw := json.RawMessage(strconv.FormatInt(id, 10))
	ch := make(chan *message, 1)

	c.pendingMu.Lock()
	if c.closed {
		c.pendingMu.Unlock()
		return nil, c.closeErr
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	if err := c.write(&message{JSONRPC: "2.0", ID: &idRaw, Method: method, Params: paramBytes}); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case msg, ok := <-ch:
		if !ok {
			return nil, c.closeErr
		}
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		_ = c.notify("$/cancelRequest", map[string]int64{"id": id})
		return nil, ctx.Err()
	}
}

func (c *conn) notify(method string, params any) error {
	paramBytes, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(&message{JSONRPC: "2.0", Method: method, Params: paramBytes})
}

func (c *conn) write(msg *message) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if _, err := fmt.Fprintf(c.writer, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return err
	}
	_, err = c.writer.Write(body)
	return err
}

func readMessage(r *bufio.Reader) (*message, error) {
	header, err := textproto.NewReader(r).ReadMIMEHeader()
	if err != nil {
		return nil, err
	}
	length, err := strconv.Atoi(header.Get("Content-Length"))
	if err != nil || length <= 0 {
		return nil, errors.New("missing or invalid Content-Length header")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	var msg message
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, fmt.Errorf("decoding message: %w", err)
	}
	return &msg, nil
}
