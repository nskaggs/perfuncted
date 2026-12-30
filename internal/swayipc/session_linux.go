package swayipc

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

var bootID = sync.OnceValue(func() string {
	data, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data))
})

// SessionID identifies the local compositor process. Callers must get pid from
// the authenticated IPC peer and keep that connection open while using the ID.
func SessionID(pid uint32) string {
	boot := bootID()
	if pid == 0 || boot == "" {
		return ""
	}
	process := strconv.FormatUint(uint64(pid), 10)
	stat, err := os.Open("/proc/" + process + "/stat")
	if err != nil {
		return ""
	}
	defer stat.Close()
	var buffer [1024]byte
	offset := 0
	for offset < len(buffer) {
		n, err := stat.Read(buffer[offset:])
		offset += n
		if err == io.EOF {
			break
		}
		if err != nil {
			return ""
		}
	}
	data := buffer[:offset]
	if offset == len(buffer) {
		// Preserve support for stat records longer than the common case.
		rest, err := io.ReadAll(stat)
		if err != nil {
			return ""
		}
		data = append(data, rest...)
	}
	start := processStartTime(data)
	if start == "" {
		return ""
	}
	return boot + "/" + process + "/" + start
}

func processStartTime(data []byte) string {
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return ""
	}
	state, fields, ok := bytes.Cut(bytes.TrimLeft(data[end+1:], " "), []byte(" "))
	if !ok || bytes.Equal(state, []byte("Z")) {
		return ""
	}
	// Skip fields 4 through 21 after the process state.
	for range 18 {
		_, fields, ok = bytes.Cut(bytes.TrimLeft(fields, " "), []byte(" "))
		if !ok {
			return ""
		}
	}
	field, _, _ := bytes.Cut(bytes.TrimLeft(fields, " "), []byte(" "))
	start, err := strconv.ParseUint(string(field), 10, 64)
	if err != nil || start == 0 {
		return ""
	}
	return string(field)
}
