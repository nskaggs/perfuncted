//go:build ignore

// Measures cancellation of an actual pending Screenshot portal request.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const screenshotInterface = "org.freedesktop.portal.Screenshot"
const requestInterface = "org.freedesktop.portal.Request"

func field[T any](msg *dbus.Message, name dbus.HeaderField) T {
	value, _ := msg.Headers[name].Value().(T)
	return value
}

func pressure() map[string]map[string]any {
	measured := make(map[string]map[string]any)
	for _, kind := range []string{"cpu", "memory", "io"} {
		data, err := os.ReadFile(filepath.Join("/proc/pressure", kind))
		if err != nil {
			continue
		}
		line, _, _ := strings.Cut(string(data), "\n")
		var avg, avg60, avg300 float64
		var total uint64
		if n, _ := fmt.Sscanf(line, "some avg10=%f avg60=%f avg300=%f total=%d", &avg, &avg60, &avg300, &total); n == 4 && avg >= 0 && avg <= 100 {
			measured[kind] = map[string]any{"avg10_pct": avg, "total_us": total}
		}
	}
	return measured
}

func main() {
	if len(os.Args) != 4 || (os.Args[3] != "close" && os.Args[3] != "no-close") {
		log.Fatal("usage: portal-cancel BINARY OUT close|no-close")
	}
	out := os.Args[2]
	monitor, err := dbus.ConnectSessionBus()
	if err != nil {
		log.Fatal(err)
	}
	defer monitor.Close()
	var portal string
	if err := monitor.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, "org.freedesktop.portal.Desktop").Store(&portal); err != nil {
		log.Fatal(err)
	}
	if err := monitor.BusObject().Call("org.freedesktop.DBus.Monitoring.BecomeMonitor", 0, []string{
		"type='method_call',interface='" + screenshotInterface + "',member='Screenshot'",
		"type='method_call',interface='" + requestInterface + "',member='Close'",
		"type='method_return',sender='" + portal + "'",
	}, uint32(0)).Err; err != nil {
		log.Fatal(err)
	}
	messages := make(chan *dbus.Message, 512)
	monitor.Eavesdrop(messages)
	result, err := measure(messages, portal, os.Args[1], filepath.Join(out, "canceled.png"))
	_, sent := result["close_sent_ms"]
	if err == nil && sent != (os.Args[3] == "close") {
		err = fmt.Errorf("unexpected Request.Close dispatch: %t", sent)
	}
	if err != nil {
		result["error"] = err.Error()
	}
	result["ok"] = err == nil
	if label := os.Getenv("PF_PORTAL_BENCH_ARM"); label != "" {
		iteration, parseErr := strconv.Atoi(os.Getenv("PF_PORTAL_BENCH_ITERATION"))
		if parseErr != nil || iteration < 0 {
			log.Fatal("invalid portal trial iteration")
		}
		result["binary"], result["iteration"], result["warmup"] = label, iteration, iteration == 0
		result["expected_close"] = os.Args[3] == "close"
	}
	data, encodeErr := json.Marshal(result)
	if encodeErr != nil {
		log.Fatal(encodeErr)
	}
	if writeErr := os.WriteFile(filepath.Join(out, "portal-cancel-attempt.json"), append(data, '\n'), 0o600); writeErr != nil {
		log.Fatal(writeErr)
	}
	fmt.Println(string(data))
	if err != nil {
		log.Fatal(err)
	}
}

func measure(messages <-chan *dbus.Message, portal, binary, png string) (map[string]any, error) {
	result := map[string]any{"host_before": pressure()}
	defer func() { result["host_after"] = pressure() }()
	ms := func(since time.Time) float64 { return float64(time.Since(since)) / float64(time.Millisecond) }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, binary, "screen", "grab", "--out", png)
	cmd.Stderr = &stderr
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return result, err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		cancel()
		if exited != nil {
			<-exited
		}
	}()
	var client string
	var handle dbus.ObjectPath
	var requestSerial uint32
	var stoppedAt time.Time
	var finish <-chan time.Time
	for {
		select {
		case msg := <-messages:
			switch msg.Type {
			case dbus.TypeMethodCall:
				switch field[string](msg, dbus.FieldInterface) {
				case screenshotInterface:
					if client == "" {
						client = field[string](msg, dbus.FieldSender)
						requestSerial = msg.Serial()
						result["client"] = client
					}
				case requestInterface:
					if field[string](msg, dbus.FieldSender) == client &&
						field[string](msg, dbus.FieldDestination) == portal &&
						field[dbus.ObjectPath](msg, dbus.FieldPath) == handle &&
						!stoppedAt.IsZero() {
						result["close_sent_ms"] = ms(stoppedAt)
						// The monitor observes the Close request on the bus; this
						// does not prove the portal processed it or dismissed UI.
						result["received_ms"] = ms(started)
					}
				}
			case dbus.TypeMethodReply:
				if field[string](msg, dbus.FieldSender) != portal || field[string](msg, dbus.FieldDestination) != client {
					continue
				}
				serial := field[uint32](msg, dbus.FieldReplySerial)
				if serial == requestSerial && len(msg.Body) == 1 && stoppedAt.IsZero() {
					handle, _ = msg.Body[0].(dbus.ObjectPath)
					if !handle.IsValid() || !strings.HasPrefix(string(handle), "/org/freedesktop/portal/desktop/request/") {
						return result, fmt.Errorf("unexpected Screenshot handle %v", msg.Body)
					}
					result["handle"] = handle
					stoppedAt = time.Now()
					if err := cmd.Process.Signal(os.Interrupt); err != nil {
						return result, err
					}
				}
			}
		case err := <-exited:
			exited = nil
			result["command_ms"] = ms(started)
			if usage := cmd.ProcessState; usage != nil {
				user := float64(usage.UserTime()) / float64(time.Millisecond)
				system := float64(usage.SystemTime()) / float64(time.Millisecond)
				result["cpu_ms"], result["user_cpu_ms"], result["system_cpu_ms"] = user+system, user, system
			}
			if stoppedAt.IsZero() || err == nil || !strings.Contains(stderr.String(), "context canceled") {
				return result, fmt.Errorf("unexpected capture exit %v: %s", err, stderr.String())
			}
			if _, err := os.Stat(png); !os.IsNotExist(err) {
				return result, fmt.Errorf("canceled capture left output: stat=%v", err)
			}
			result["stop_ms"] = ms(stoppedAt)
			result["verified_ms"] = ms(started)
			timer := time.NewTimer(15 * time.Millisecond)
			defer timer.Stop()
			finish = timer.C
		case <-finish:
			if received, ok := result["received_ms"].(float64); ok {
				result["verified_ms"] = max(received, result["verified_ms"].(float64))
			}
			return result, nil
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
}
