package calib

import (
	"syscall"
	"unsafe"
)

var slpiEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetLogicalProcessorInformationEx")

// physicalCores : cœurs physiques par GetLogicalProcessorInformationEx
// (RelationProcessorCore) ; 0 si illisible.
func physicalCores() int {
	var size uint32
	slpiEx.Call(0, 0, uintptr(unsafe.Pointer(&size))) // ERROR_INSUFFICIENT_BUFFER : taille requise
	if size == 0 {
		return 0
	}
	buf := make([]byte, size)
	if r, _, _ := slpiEx.Call(0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size))); r == 0 {
		return 0
	}
	return coresFromSLPI(buf[:size])
}
