package main

import (
	"context"
	"errors"
	"io"
	"strconv"

	"github.com/nskaggs/perfuncted/v2"
	"github.com/nskaggs/perfuncted/v2/internal/capability"
	"github.com/nskaggs/perfuncted/v2/internal/contextutil"
	"github.com/nskaggs/perfuncted/v2/internal/env"
	"github.com/nskaggs/perfuncted/v2/output"
)

// A non-empty buffer contains one complete, successfully written inventory.
// Larger inventories flush complete rows and retain only the scratch space.
type plainOutputBuffer []byte

func (storage *plainOutputBuffer) write(out io.Writer, outputs []output.Info, script bool) error {
	if *storage == nil {
		size := 1536
		if script {
			size = 2048
		}
		*storage = make(plainOutputBuffer, 0, size)
	}
	*storage = (*storage)[:0]
	lines := *storage
	complete := true
	writer := completeCLIWriter{out}
	for _, info := range outputs {
		// Allow for eight signed decimal fields and all delimiters and labels.
		// Flush complete rows before the next one would grow the buffer.
		if len(lines) > 0 && cap(lines)-len(lines) < 200+len(info.Name)+len(info.Backend) {
			if _, err := writer.Write(lines); err != nil {
				return err
			}
			lines = lines[:0]
			complete = false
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
		lines = append(lines, '\n')
		if len(lines) >= cap(*storage) {
			if _, err := writer.Write(lines); err != nil {
				return err
			}
			lines = lines[:0]
			complete = false
		}
	}
	if len(lines) != 0 {
		_, err := writer.Write(lines)
		if err == nil && complete {
			*storage = lines
		}
		return err
	}
	return nil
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

// listHostOutputs owns a backend for the duration of an exact host query.
// The command tree still supplies a session when tracing or options need one.
func listHostOutputs(ctx context.Context, out io.Writer, format string) error {
	ctx = contextutil.Default(ctx)
	if err := contextutil.ErrorWithCause(ctx); err != nil {
		return err
	}
	policy := perfuncted.DefaultTimeoutPolicy
	ctx = contextutil.WithOutputListStartup(ctx)
	startup, stopStartup := context.WithTimeout(ctx, policy.Startup)
	// Output discovery uses only display routing, and never launches a helper.
	rt := env.CurrentFor("DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "WAYLAND_SOCKET")
	lister, err := output.OpenRuntimeContext(startup, rt)
	startupErr := contextutil.ErrorWithCause(startup)
	stopStartup()
	if lister != nil {
		defer lister.Close()
	}
	if startupErr != nil {
		return startupErr
	}
	if err != nil {
		return &perfuncted.CapabilityError{
			Capability: perfuncted.CapabilityOutputs,
			Operation:  "open",
			Err:        errors.Join(perfuncted.ErrUnavailable, err),
		}
	}
	query, stopQuery := context.WithTimeout(ctx, policy.Medium)
	defer stopQuery()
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
func appendOutputJSON(dst []byte, o output.Info) []byte {
	dst = strconv.AppendBool(append(dst, `{"available":`...), o.Available)
	dst = appendCLIJSONString(append(dst, `,"backend":`...), o.Backend)
	dst = appendCLIJSONString(append(dst, `,"description":`...), o.Description)
	dst = strconv.AppendInt(append(dst, `,"geometry":{"x":`...), int64(o.Geometry.X), 10)
	dst = strconv.AppendInt(append(dst, `,"y":`...), int64(o.Geometry.Y), 10)
	dst = strconv.AppendInt(append(dst, `,"w":`...), int64(o.Geometry.W), 10)
	dst = strconv.AppendInt(append(dst, `,"h":`...), int64(o.Geometry.H), 10)
	dst = appendCLIJSONString(append(dst, `},"make":`...), o.Make)
	dst = appendCLIJSONString(append(dst, `,"model":`...), o.Model)
	dst = appendCLIJSONString(append(dst, `,"name":`...), o.Name)
	dst = strconv.AppendInt(append(dst, `,"physical_h":`...), int64(o.PhysicalH), 10)
	dst = strconv.AppendInt(append(dst, `,"physical_w":`...), int64(o.PhysicalW), 10)
	dst = strconv.AppendBool(append(dst, `,"primary":`...), o.Primary)
	dst = appendCLIJSONString(append(dst, `,"reason":`...), o.Reason)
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
