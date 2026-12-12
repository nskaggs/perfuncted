package xgb

import (
	"context"
	"fmt"
	"io"
	"time"
)

// SerialReader owns a private X11 connection for sequential requests.
// A caller must serialize its requests.
type SerialReader struct {
	conn         *Conn
	socket       io.ReadWriteCloser
	interrupt    func()
	repeatedDone <-chan struct{}
	frame        [32]byte
	replyStorage []byte
}

// OpenSerialReader uses the usual XGB display and authority handshake.
func OpenSerialReader(ctx context.Context, display string) (*SerialReader, error) {
	if display == "" {
		return nil, fmt.Errorf("xgb: serial reader requires an explicit display")
	}
	setup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c := &Conn{}
	if err := c.connectContext(setup, display); err != nil {
		return nil, err
	}
	socket, interrupt := serialTransport(c.conn)
	return &SerialReader{conn: c, socket: socket, interrupt: interrupt}, nil
}

// ReservePayloadReplyStorage makes the private reader reuse owned frame bytes
// for small payload-bearing replies. Call only before the first request.
func (r *SerialReader) ReservePayloadReplyStorage(size int) { r.replyStorage = make([]byte, size) }

func (r *SerialReader) DefaultScreen() int { return r.conn.DefaultScreen }
func (r *SerialReader) SetupBytes() []byte { return r.conn.SetupBytes }
func (r *SerialReader) Close() error       { return r.socket.Close() }

// Interrupt wakes a pending request and renders this private stream unusable.
// It may run concurrently with an in-flight request.
func (r *SerialReader) Interrupt() { r.interrupt() }

// ReadReply sends one request and returns its reply, valid until the next
// request. Cancellation during I/O or a broken frame closes the connection.
func (r *SerialReader) ReadReply(ctx context.Context, request []byte) ([]byte, error) {
	return r.roundTrip(ctx, request, false, 0)
}

// ReadRepeatedReply shares an interrupt callback across serialized requests
// whose context has a common cancellation lifetime. The caller must cancel
// that lifetime when the sequence ends and retire the reader afterwards.
func (r *SerialReader) ReadRepeatedReply(ctx context.Context, request []byte) ([]byte, error) {
	return r.repeatedRoundTrip(ctx, request, false)
}

// ReadRepeatedReplyAfterVoid sends one void request followed by a reply
// request. The latter checks the former and supplies its own reply.
func (r *SerialReader) ReadRepeatedReplyAfterVoid(ctx context.Context, requests []byte) ([]byte, error) {
	return r.repeatedRoundTrip(ctx, requests, true)
}

func (r *SerialReader) repeatedRoundTrip(ctx context.Context, request []byte, checkedVoid bool) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	done := ctx.Done()
	if done == nil || (r.repeatedDone != nil && r.repeatedDone != done) {
		return nil, fmt.Errorf("xgb: repeated requests require the same cancellation lifetime")
	}
	if r.repeatedDone == nil {
		r.repeatedDone = done
		context.AfterFunc(ctx, r.interrupt)
	}
	reply, err := r.readReply(request, checkedVoid, 0)
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = r.Close()
		return nil, ctxErr
	}
	return reply, err
}

// ReadPayloadReply accepts up to maxBytes of data after the 32-byte header.
// Its bytes are valid until the next request.
func (r *SerialReader) ReadPayloadReply(ctx context.Context, request []byte, maxBytes int) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("xgb: invalid reply payload limit")
	}
	return r.roundTrip(ctx, request, false, maxBytes)
}

// CheckVoid checks one request by sending a GetInputFocus barrier after it.
func (r *SerialReader) CheckVoid(ctx context.Context, request []byte) error {
	_, err := r.roundTrip(ctx, append(request, r.conn.getInputFocusRequest()...), true, 0)
	return err
}

func (r *SerialReader) roundTrip(ctx context.Context, request []byte, checkedVoid bool, maxBytes int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, r.interrupt)
	reply, err := r.readReply(request, checkedVoid, maxBytes)
	if !stop() {
		_ = r.Close()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return reply, err
}

func (r *SerialReader) readReply(request []byte, checkedVoid bool, maxBytes int) (_ []byte, resultErr error) {
	defer func() {
		if _, protocolError := resultErr.(Error); resultErr != nil && (maxBytes == 0 || !protocolError) {
			_ = r.Close()
		}
	}()
	sequence := r.conn.newSequenceId()
	if checkedVoid {
		sequence = r.conn.newSequenceId()
	}
	if err := r.write(request); err != nil {
		return nil, err
	}
	return r.readFrame(sequence, checkedVoid, maxBytes)
}

func (r *SerialReader) write(request []byte) error {
	n, err := r.socket.Write(request)
	if err != nil {
		return err
	}
	if n != len(request) {
		return io.ErrShortWrite
	}
	return nil
}

func (r *SerialReader) readFrame(sequence uint16, checkedVoid bool, maxBytes int) ([]byte, error) {
	for {
		frame := r.frame[:]
		if _, err := io.ReadFull(r.socket, frame); err != nil {
			return nil, err
		}
		switch frame[0] {
		case 0, 1:
			observed := Get16(frame[2:])
			if observed != sequence && !(checkedVoid && frame[0] == 0 && observed == sequence-1) {
				return nil, fmt.Errorf("xgb: unexpected reply sequence %d, want %d", observed, sequence)
			}
			if frame[0] == 0 {
				if decode := r.conn.errorDecoder(int(frame[1])); decode != nil {
					return nil, decode(frame)
				}
				return nil, fmt.Errorf("xgb: unexpected error code %d", frame[1])
			}
			size := uint64(Get32(frame[4:])) * 4
			if size > uint64(maxBytes) || size > uint64(int(^uint(0)>>1)-len(frame)) {
				return nil, fmt.Errorf("xgb: reply payload exceeds %d bytes", maxBytes)
			}
			if size != 0 {
				length := len(frame) + int(size)
				var full []byte
				if length <= len(r.replyStorage) {
					full = r.replyStorage[:length]
				} else {
					full = make([]byte, length)
				}
				copy(full, frame)
				_, err := io.ReadFull(r.socket, full[len(frame):])
				return full, err
			}
			return frame, nil
		default:
			if frame[0]&127 == 35 { // GenericEvent can carry a trailing payload.
				if _, err := readGenericEvent(r.socket, frame); err != nil {
					return nil, err
				}
			}
		}
	}
}

// ReadFixedBatch sends concatenated requests and visits one fixed reply per
// request, in sequence. visit must consume each reply before returning.
func (r *SerialReader) ReadFixedBatch(ctx context.Context, requests []byte, count int, visit func(int, []byte)) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, r.interrupt)
	defer func() {
		if !stop() || resultErr != nil {
			_ = r.Close()
		}
		if err := ctx.Err(); err != nil {
			resultErr = err
		}
	}()
	if err := r.write(requests); err != nil {
		return err
	}
	for i := 0; i < count; i++ {
		reply, err := r.readFrame(r.conn.newSequenceId(), false, 0)
		if err != nil {
			return err
		}
		visit(i, reply)
	}
	return nil
}
