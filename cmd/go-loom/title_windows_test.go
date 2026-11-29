package main

import (
	"syscall"
	"testing"
	"unsafe"
)

// WEB-01 : sous Windows, la console porte un titre qui dit que la fermer arrête go-loom.
func TestConsoleTitle(t *testing.T) {
	k := syscall.NewLazyDLL("kernel32.dll")
	if w, _, _ := k.NewProc("GetConsoleWindow").Call(); w == 0 {
		t.Skip("pas de console attachée")
	}
	setConsoleTitle()
	buf := make([]uint16, 256)
	n, _, _ := k.NewProc("GetConsoleTitleW").Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if got := syscall.UTF16ToString(buf[:n]); got != consoleTitle {
		t.Fatalf("titre : %q", got)
	}
}
