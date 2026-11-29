package main

import (
	"syscall"
	"unsafe"
)

// consoleTitle : titre de la console Windows (WEB-01), texte de Loom.
const consoleTitle = "Loom - fermer cette fenetre arrete Loom (modele decharge)"

// setConsoleTitle pose le titre ; sans console (lancement par la fenêtre liée), sans effet.
func setConsoleTitle() {
	p, err := syscall.UTF16PtrFromString(consoleTitle)
	if err != nil {
		return
	}
	syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleTitleW").Call(uintptr(unsafe.Pointer(p)))
}
