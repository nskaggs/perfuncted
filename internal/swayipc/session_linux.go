package swayipc

import (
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
	data, err := os.ReadFile("/proc/" + process + "/stat")
	if err != nil {
		return ""
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return ""
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) <= 19 || fields[0] == "Z" {
		return ""
	}
	if start, parseErr := strconv.ParseUint(fields[19], 10, 64); parseErr != nil || start == 0 {
		return ""
	}
	return boot + "/" + process + "/" + fields[19]
}
