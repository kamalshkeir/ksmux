package ws

import (
	"io"
	"time"
)

// WriteTask represents a write operation to be executed
type WriteTask struct {
	frames   [][]byte   // Frames to write
	deadline time.Time  // Write deadline
	done     chan error // Signals completion with error if any
	conn     *Conn      // Connection to write to (changed to *Conn for mutex access)
}

func NewWriteTask(frames [][]byte, deadline time.Time, done chan error, conn *Conn) *WriteTask {
	return &WriteTask{
		frames:   frames,
		deadline: deadline,
		done:     done,
		conn:     conn,
	}
}

func (t *WriteTask) Execute() error {
	if t.conn == nil {
		t.done <- errWriteClosed
		return errWriteClosed
	}

	// Set deadline
	if err := t.conn.conn.SetWriteDeadline(t.deadline); err != nil {
		t.done <- err
		return err
	}

	// Write all frames
	for _, frame := range t.frames {
		t.conn.writeMu.Lock()
		_, err := t.conn.conn.Write(frame)
		t.conn.writeMu.Unlock()
		if err != nil {
			t.done <- err
			return err
		}
	}

	t.done <- nil
	return nil
}

// ReadTask represents a read operation to be executed
type ReadTask struct {
	conn *Conn
	done chan readResult
}

func NewReadTask(conn *Conn, done chan readResult) *ReadTask {
	return &ReadTask{
		conn: conn,
		done: done,
	}
}

func (t *ReadTask) Execute() error {
	messageType, r, err := t.conn.NextReader()
	if err != nil {
		select {
		case t.done <- readResult{messageType: messageType, err: err}:
		default:
		}
		return err
	}

	// io.ReadAll returns a freshly allocated slice owned by the caller, so no
	// extra copy is needed.
	data, err := io.ReadAll(r)
	if err != nil {
		select {
		case t.done <- readResult{messageType: messageType, err: err}:
		default:
		}
		return err
	}

	select {
	case t.done <- readResult{
		messageType: messageType,
		data:        data,
		err:         nil,
	}:
	default:
		// Receiver already stopped waiting (e.g. timed out); avoid leaking a goroutine.
	}

	return nil
}
