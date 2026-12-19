//go:build linux && nativedesktop

package native_test

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

func certifyPersistentInput(t *testing.T, pf, desktop, display, receiverLog, decoyLog, receivedPath string) {
	t.Helper()
	receiverBefore := len(keys.FindAllString(read(receiverLog), -1))
	decoyBefore := len(keys.FindAllString(read(decoyLog), -1))
	priorText := read(receivedPath)
	var out string
	var err error
	var states []string
	if desktop == "GNOME" {
		const frames = `{"id":1,"op":"type","text":"pf-session"}
{"id":2,"op":"keydown","key":"enter"}
{"id":3,"op":"keydown","key":"enter"}
{"id":4,"op":"type","text":"é"}
{"id":5,"op":"keyup","key":"enter"}
{"id":6,"op":"shutdown"}
`
		states = []string{"completed", "completed", "not_dispatched", "not_dispatched", "completed", "completed"}
		cmd := exec.CommandContext(t.Context(), pf, "input", "session")
		cmd.Stdin = strings.NewReader(frames)
		var raw []byte
		raw, err = cmd.CombinedOutput()
		out = string(raw)
	} else {
		const frames = `{"id":1,"op":"keydown","key":"f8"}
{"id":2,"op":"keydown","key":"f8"}
{"id":3,"op":"keydown","key":"not-a-real-key"}
{"id":4,"op":"keyup","key":"not-a-real-key"}
{"id":5,"op":"type","text":"embedded\u0000nul"}
{"id":6,"op":"move","x":-999999,"y":-999999}
{"id":7,"op":"click","x":-999999,"y":-999999,"button":1}
{"id":8,"op":"keyup","key":"f8"}
{"id":9,"op":"shutdown"}
`
		states = []string{"completed", "not_dispatched", "not_dispatched", "not_dispatched", "not_dispatched", "not_dispatched", "not_dispatched", "completed", "completed"}
		out, err = portalInput(t, pf, display, true, frames, "input", "session")
	}
	if err != nil {
		t.Fatalf("persistent input: %v: %s", err, out)
	}
	dec := json.NewDecoder(strings.NewReader(out))
	for i, state := range states {
		var receipt struct {
			ID    int
			State string
		}
		if err := dec.Decode(&receipt); err != nil || receipt.ID != i+1 || receipt.State != state {
			t.Fatalf("receipt %d: %+v, %v: %s", i+1, receipt, err, out)
		}
	}
	want := receiverBefore + 2
	if desktop == "GNOME" {
		want += 2 * len("pf-session")
		wait(t, "persistent terminal line", func() bool { return read(receivedPath) == priorText+"pf-session\n" })
	}
	wait(t, "persistent key release", func() bool { return len(keys.FindAllString(read(receiverLog), -1)) >= want })
	if len(keys.FindAllString(read(receiverLog), -1)) != want || len(keys.FindAllString(read(decoyLog), -1)) != decoyBefore {
		t.Fatal("persistent keyboard events reached an unexpected recipient or were repeated")
	}
}
