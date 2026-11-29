package tools

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

func newProcessGroup(*exec.Cmd) {}

// killTree tue le processus et sa descendance (`taskkill /F /T`, 10 s max), sinon le
// seul processus (OUT-30).
func killTree(cmd *exec.Cmd) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run() != nil {
		cmd.Process.Kill()
	}
}

// osLabel : « Windows 11 » dès la build 22000, sinon « Windows 10 ».
func osLabel() string {
	var v struct {
		size, major, minor, build, platform uint32
		csd                                 [128]uint16
	}
	v.size = uint32(unsafe.Sizeof(v))
	proc := syscall.NewLazyDLL("ntdll.dll").NewProc("RtlGetVersion")
	if proc.Find() != nil {
		return "Windows"
	}
	proc.Call(uintptr(unsafe.Pointer(&v)))
	if v.build >= 22000 {
		return "Windows 11"
	}
	return "Windows 10"
}
