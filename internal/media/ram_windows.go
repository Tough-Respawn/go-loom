package media

import (
	"syscall"
	"unsafe"
)

var globalMemoryStatusEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

// RAMAvailableMB rend la RAM physique disponible en Mo, 0 si inconnue (MOD-43).
func RAMAvailableMB() int {
	var st struct {
		Length, MemoryLoad                          uint32
		TotalPhys, AvailPhys, TotalPage, AvailPage  uint64
		TotalVirtual, AvailVirtual, AvailExtVirtual uint64
	}
	st.Length = uint32(unsafe.Sizeof(st))
	if r, _, _ := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return 0
	}
	return int(st.AvailPhys >> 20)
}
