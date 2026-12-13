package xgb

import (
	"context"
	"fmt"
	"io"
)

// SerialReader owns a private X11 connection for sequential requests.
// A caller must serialize its requests.
type SerialReader struct {
	conn         *Conn
	socket       io.ReadWriteCloser
	interrupt    func()
	repeatedDone <-chan struct{}
	frame        [36]byte
	replyStorage []byte
}

// OpenSerialReader uses the usual XGB display and authority handshake.
func OpenSerialReader(ctx context.Context, display string) (*SerialReader, error) {
	if display == "" {
		return nil, fmt.Errorf("xgb: serial reader requires an explicit display")
	}
	// Use the same private stream as other inline root readers. No XGB
	// request or response goroutines will share this socket.
	c := &Conn{inlineResponses: true, RootHeader: new([40]byte)}
	if err := c.connectContext(ctx, display, nil, nil, nil); err != nil {
		return nil, err
	}
	socket, interrupt := serialTransport(c.conn)
	// Setup may have read the start of an event. Drain that prefix before
	// reading subsequent frames directly from the serial transport.
	reader := c.inlineReader
	c.inlineReader = nil
	if n := reader.Buffered(); n > 0 {
		socket = struct {
			io.Reader
			io.Writer
			io.Closer
		}{io.MultiReader(io.LimitReader(reader, int64(n)), socket), socket, socket}
	} else {
		releaseRootReader(reader)
	}
	return &SerialReader{conn: c, socket: socket, interrupt: interrupt}, nil
}

// RootWindow returns the selected screen root from the authenticated setup.
func (r *SerialReader) RootWindow() uint32 { return Get32(r.conn.RootHeader[:]) }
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

// PayloadReader shares the interrupt for a sequence of dependent property
// requests. Use one context throughout. Finish before releasing the stream.
type PayloadReader struct {
	reader *SerialReader
	stop   func() bool
}

func (r *SerialReader) BeginPayloads(ctx context.Context) PayloadReader {
	return PayloadReader{r, context.AfterFunc(ctx, r.interrupt)}
}

func (p PayloadReader) Finish() {
	if !p.stop() {
		_ = p.reader.Close()
	}
}

// ReadPayloadReply accepts up to maxBytes after the header, borrowed until
// the next request on this stream.
func (p PayloadReader) ReadPayloadReply(ctx context.Context, request []byte, maxBytes int) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("xgb: invalid reply payload limit")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reply, err := p.reader.readReply(request, false, maxBytes)
	if canceled := ctx.Err(); canceled != nil {
		return nil, canceled
	}
	return reply, err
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
		frame := r.replyStorage
		if frame == nil {
			frame = r.frame[:32]
		}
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
				// Keep one-word properties in the header buffer. Reuse
				// larger frames up to a 1024-word property on this stream.
				if length > cap(frame) {
					full := make([]byte, length)
					copy(full, frame)
					frame = full[:32]
					if length <= 32+4096 {
						r.replyStorage = frame
					}
				}
				full := frame[:length]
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
