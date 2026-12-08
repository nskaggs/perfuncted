package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const pasteFixture = "benchmarks/competitive/recipes/fixture-reset.py"
const pastePayload = "Clipboard sample: café 世界"

type pasteFocus func(context.Context, *exec.Cmd) (func(context.Context) error, error)

func samplePaste(ctx context.Context, dispatch func(context.Context, string) error, focus pasteFocus) error {
	// A new entry for each arm avoids retaining old text or an outstanding
	// selection request from a prior arm.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	reader, writer, err := os.Pipe()
	if err != nil {
		return failure("setup", err)
	}
	defer reader.Close()
	defer writer.Close()
	stop := context.AfterFunc(ctx, func() { _ = reader.Close() })
	defer stop()
	app := exec.CommandContext(ctx, toolPath("python3"), pasteFixture)
	app.ExtraFiles = []*os.File{writer}
	app.Env = append(app.Environ(), "BENCH_LOG=/proc/self/fd/3")
	app.Stderr = os.Stderr
	events := bufio.NewScanner(reader)
	verifyFocus, err := focus(ctx, app)
	if app.Process != nil {
		defer func() { _ = app.Process.Kill(); _ = app.Wait() }()
	}
	if err != nil {
		return failure("setup", err)
	}
	if closeErr := writer.Close(); closeErr != nil {
		return failure("setup", closeErr)
	}

	// Keep byte count and character mix fixed while excluding a successful
	// read from an earlier sample's clipboard owner.
	var nonce [4]byte
	if _, randomErr := rand.Read(nonce[:]); randomErr != nil {
		return failure("setup", randomErr)
	}
	payload := fmt.Sprintf("%s %x", pastePayload, nonce)
	start := time.Now()
	if dispatchErr := dispatch(ctx, payload); dispatchErr != nil {
		return failure("verification", dispatchErr)
	}
	command := float64(time.Since(start)) / float64(time.Millisecond)
	if verifyErr := verifyPastedText(events, payload); verifyErr != nil {
		return failure("verification", verifyErr)
	}
	observed := float64(time.Since(start)) / float64(time.Millisecond)
	if err := verifyFocus(ctx); err != nil {
		return failure("verification", err)
	}
	return emit(receipt{OK: true, Value: &command, Diagnostics: map[string]float64{"verified_ms": observed}})
}

func focusX11Paste(ctx context.Context, app *exec.Cmd) (func(context.Context) error, error) {
	if err := app.Start(); err != nil {
		return nil, err
	}
	window, err := run(ctx, toolPath("xdotool"), "search", "--all", "--sync", "--onlyvisible", "--pid", fmt.Sprint(app.Process.Pid), "--name", "^PF Benchmark Fixture$")
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(string(window))
	if _, activateErr := run(ctx, toolPath("xdotool"), "windowactivate", "--sync", target); activateErr != nil {
		return nil, activateErr
	}
	return func(ctx context.Context) error {
		focused, err := run(ctx, toolPath("xdotool"), "getactivewindow")
		if err != nil || strings.TrimSpace(string(focused)) != target {
			return fmt.Errorf("paste fixture focus changed: %q %w", focused, err)
		}
		return nil
	}, nil
}

func dispatchX11Paste(ctx context.Context, tool, bin, payload string) error {
	if tool == "pf" {
		_, err := run(ctx, bin, "paste", payload)
		return err
	}
	xclip := toolPath("xclip")
	write := exec.CommandContext(ctx, xclip, "-selection", "clipboard", "-in")
	write.Stdin = strings.NewReader(payload)
	write.Stderr = os.Stderr
	if err := write.Run(); err != nil {
		return err
	}
	selection, err := run(ctx, xclip, "-selection", "clipboard", "-out")
	if err != nil {
		return err
	}
	if string(selection) != payload {
		return errors.New("peer selection bytes unavailable before dispatch")
	}
	_, err = run(ctx, bin, "key", "--delay", "0", "ctrl+v")
	return err
}

func verifyPastedText(scanner *bufio.Scanner, payload string) error {
	var lastKey string
	for scanner.Scan() {
		var event []json.RawMessage
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return err
		}
		if len(event) != 2 {
			continue
		}
		if string(event[0]) == `"key"` {
			lastKey = string(event[1])
		}
		if string(event[0]) != `"text"` {
			continue
		}
		var text string
		if err := json.Unmarshal(event[1], &text); err != nil {
			return err
		}
		if text != payload {
			return fmt.Errorf("entry received unexpected text %q", text)
		}
		return nil
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("entry did not receive clipboard bytes (last GTK key %q): %w", lastKey, err)
	}
	return errors.New("entry did not receive the clipboard selection")
}
