package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/internal/jsonutil"
	"github.com/nskaggs/perfuncted/v2/internal/x11"
	"github.com/nskaggs/perfuncted/v2/output"
)

// A non-empty buffer contains one complete, successfully written inventory.
// Larger inventories flush complete rows and retain only the scratch space.
type plainOutputBuffer []byte

const plainOutputSize = 1536

// A direct file write finishes using the scratch bytes before returning.
func writePlainOutputFile(file *os.File, outputs []output.Info) error {
	var scratch [plainOutputSize]byte
	lines := scratch[:0]
	for len(outputs) > 0 {
		lines, outputs = appendOutputRows(lines[:0], outputs, false, len(scratch))
		if _, err := file.Write(lines); err != nil {
			return err
		}
	}
	return nil
}

func (storage *plainOutputBuffer) write(out io.Writer, outputs []output.Info, script bool) error {
	if *storage == nil {
		size := plainOutputSize
		if script {
			size = 2048
		}
		*storage = make(plainOutputBuffer, 0, size)
	}
	*storage = (*storage)[:0]
	lines := *storage
	complete := true
	writer := completeCLIWriter{out}
	for len(outputs) > 0 {
		lines, outputs = appendOutputRows(lines[:0], outputs, script, cap(*storage))
		if _, err := writer.Write(lines); err != nil {
			return err
		}
		if complete && len(outputs) == 0 && len(lines) < cap(*storage) {
			*storage = lines
		}
		complete = false
	}
	return nil
}

// Return a batch of complete rows and the inventory still to be written.
// Even a row larger than the normal buffer is emitted in one piece.
func appendOutputRows(lines []byte, outputs []output.Info, script bool, limit int) ([]byte, []output.Info) {
	for i, info := range outputs {
		// Allow for nine numeric fields and all delimiters and labels.
		// Flush complete rows before the next one would grow the buffer.
		if len(lines) > 0 && cap(lines)-len(lines) < 230+len(info.Name)+len(info.Backend) {
			return lines, outputs[i:]
		}
		lines = append(lines, info.Name...)
		lines = append(lines, '\t')
		lines = append(lines, info.Backend...)
		lines = append(lines, '\t')
		if !script {
			lines = append(lines, "geometry="...)
		}
		lines = strconv.AppendInt(lines, int64(info.Geometry.X), 10)
		lines = strconv.AppendInt(append(lines, ','), int64(info.Geometry.Y), 10)
		lines = strconv.AppendInt(append(lines, ','), int64(info.Geometry.W), 10)
		lines = strconv.AppendInt(append(lines, ','), int64(info.Geometry.H), 10)
		if script {
			lines = appendOutputScale(append(lines, "\tscale="...), info)
		}
		lines = strconv.AppendInt(append(lines, "\tresolution="...), int64(info.ResolutionW), 10)
		lines = strconv.AppendInt(append(lines, 'x'), int64(info.ResolutionH), 10)
		if !script {
			lines = appendOutputScale(append(lines, "\tscale="...), info)
		}
		if info.RefreshMilliHz > 0 {
			lines = strconv.AppendFloat(append(lines, "\trefresh="...), float64(info.RefreshMilliHz)/1000, 'f', -1, 64)
			lines = append(lines, "Hz"...)
		}
		lines = append(lines, '\n')
		if len(lines) >= limit {
			return lines, outputs[i+1:]
		}
	}
	return lines, nil
}

func appendOutputScale(dst []byte, info output.Info) []byte {
	if info.Scale != 0 {
		return strconv.AppendInt(dst, int64(info.Scale), 10)
	}
	if info.ScaleNumerator > 0 && info.ScaleDenominator > 0 {
		dst = strconv.AppendInt(dst, int64(info.ScaleNumerator), 10)
		return strconv.AppendInt(append(dst, '/'), int64(info.ScaleDenominator), 10)
	}
	return append(dst, "unknown"...)
}

// Direct X11 connections already have a five-second setup ceiling. Enforce
// it with the serial command timer, leaving earlier caller deadlines intact.
func startDisplaySetup(serial context.Context, budget time.Duration, directX11 bool) (context.Context, contextutil.OperationCompletion, bool) {
	capped := directX11 && budget > x11.SetupTimeout
	if capped {
		budget = x11.SetupTimeout
	}
	startup, op, _ := contextutil.StartSerialOperationDeadline(serial, budget)
	return startup, op, capped
}

func displayOpenError(parent, startup context.Context, capped bool, capability perfuncted.Capability, err error) error {
	if cause := contextutil.ErrorWithCause(startup); cause != nil {
		// Preserve caller cancellation and command expiry. A timeout
		// reported by the X11 connector remains a backend open error.
		if !capped || parent.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return cause
		}
	}
	if err != nil {
		return &perfuncted.CapabilityError{Capability: capability, Operation: "open", Err: errors.Join(perfuncted.ErrUnavailable, err)}
	}
	return nil
}

// listHostOutputs owns a backend for the duration of an exact host query.
// The command tree still supplies a session when tracing or options need one.
func listHostOutputs(ctx context.Context, out io.Writer, format string) error {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	policy := perfuncted.DefaultTimeoutPolicy
	ctx = contextutil.WithOutputListStartup(ctx)
	// Discovery and list are serialized on a private lister. Keep separate
	// time budgets and share the cancellation binding across both fences.
	serial, release := contextutil.WithSerialOperationDeadlines(ctx)
	defer release()
	// Output discovery uses only display routing, and never launches a helper.
	rt := env.CurrentDisplay()
	directX11 := rt.Display() != "" && rt.Get("WAYLAND_DISPLAY") == "" && rt.Get("WAYLAND_SOCKET") == ""
	startup, op, capped := startDisplaySetup(serial, policy.Startup, directX11)
	lister, err := output.OpenRuntimeContext(startup, rt)
	op.Finish(nil)
	if lister != nil {
		defer lister.Close()
	}
	if openErr := displayOpenError(ctx, startup, capped, perfuncted.CapabilityOutputs, err); openErr != nil {
		return openErr
	}
	query, op, _ := contextutil.StartSerialOperationDeadline(serial, policy.Medium)
	defer op.Finish(nil)
	outs, err := lister.List(query)
	if queryErr := contextutil.ErrorWithCause(query); queryErr != nil {
		return queryErr
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var unsupported capability.UnsupportedError
		if errors.As(err, &unsupported) {
			err = errors.Join(perfuncted.ErrUnsupported, err)
		}
		return &perfuncted.OperationError{
			Capability: perfuncted.CapabilityOutputs,
			Operation:  "list",
			Err:        err,
		}
	}
	return writeOutputList(out, format, outs)
}

// appendOutputJSON emits the complete CLI record in its existing field order.
func appendOutputJSON(dst []byte, o *output.Info) []byte {
	dst = strconv.AppendBool(append(dst, `{"available":`...), o.Available)
	dst = jsonutil.AppendString(append(dst, `,"backend":`...), o.Backend)
	dst = jsonutil.AppendString(append(dst, `,"description":`...), o.Description)
	dst = strconv.AppendInt(append(dst, `,"geometry":{"x":`...), int64(o.Geometry.X), 10)
	dst = strconv.AppendInt(append(dst, `,"y":`...), int64(o.Geometry.Y), 10)
	dst = strconv.AppendInt(append(dst, `,"w":`...), int64(o.Geometry.W), 10)
	dst = strconv.AppendInt(append(dst, `,"h":`...), int64(o.Geometry.H), 10)
	dst = jsonutil.AppendString(append(dst, `},"make":`...), o.Make)
	dst = jsonutil.AppendString(append(dst, `,"model":`...), o.Model)
	dst = jsonutil.AppendString(append(dst, `,"name":`...), o.Name)
	dst = strconv.AppendInt(append(dst, `,"physical_h":`...), int64(o.PhysicalH), 10)
	dst = strconv.AppendInt(append(dst, `,"physical_w":`...), int64(o.PhysicalW), 10)
	dst = strconv.AppendBool(append(dst, `,"primary":`...), o.Primary)
	dst = jsonutil.AppendString(append(dst, `,"reason":`...), o.Reason)
	if o.RefreshMilliHz > 0 {
		dst = strconv.AppendInt(append(dst, `,"refresh_millihz":`...), int64(o.RefreshMilliHz), 10)
	}
	dst = strconv.AppendInt(append(dst, `,"resolution_h":`...), int64(o.ResolutionH), 10)
	dst = strconv.AppendInt(append(dst, `,"resolution_w":`...), int64(o.ResolutionW), 10)
	dst = strconv.AppendInt(append(dst, `,"scale":`...), int64(o.Scale), 10)
	dst = strconv.AppendInt(append(dst, `,"scale_denominator":`...), int64(o.ScaleDenominator), 10)
	dst = strconv.AppendInt(append(dst, `,"scale_numerator":`...), int64(o.ScaleNumerator), 10)
	if o.SwapsAxes {
		dst = append(dst, `,"swaps_axes":true`...)
	}
	return append(dst, '}')
}
