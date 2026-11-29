package tools

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")

	jobsMu sync.Mutex
	jobs   = map[int]syscall.Handle{} // pid -> Job Object de l'arbre
)

// startTree démarre cmd et le rattache à un Job Object : killTree termine alors tout
// l'arbre d'un coup, même un descendant dont le parent vient de mourir (taskkill /T
// suit les PID parents et le manquait : le lanceur de Git Bash tué juste après le
// démarrage laissait son bash enfant, vécu en test de monitor sous charge).
// ponytail: rattaché juste après le démarrage ; un petit-enfant créé dans cet
// intervalle échapperait au job (taskkill /T reste le repli).
func startTree(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	r, _, _ := createJob.Call(0, 0)
	if r == 0 {
		return nil
	}
	job := syscall.Handle(r)
	h, err := syscall.OpenProcess(0x0100|0x0001, false, uint32(cmd.Process.Pid)) // SET_QUOTA | TERMINATE
	if err == nil {
		ok, _, _ := assignJob.Call(uintptr(job), uintptr(h))
		syscall.CloseHandle(h)
		if ok != 0 {
			jobsMu.Lock()
			jobs[cmd.Process.Pid] = job
			jobsMu.Unlock()
			return nil
		}
	}
	syscall.CloseHandle(job)
	return nil
}

// waitTree attend la fin du processus et libère son job.
func waitTree(cmd *exec.Cmd) error {
	err := cmd.Wait()
	jobsMu.Lock()
	if job, ok := jobs[cmd.Process.Pid]; ok {
		syscall.CloseHandle(job)
		delete(jobs, cmd.Process.Pid)
	}
	jobsMu.Unlock()
	return err
}

// killTree tue le processus et sa descendance : son job, sinon `taskkill /F /T`
// (10 s max), sinon le seul processus (OUT-30).
func killTree(cmd *exec.Cmd) {
	jobsMu.Lock()
	job, ok := jobs[cmd.Process.Pid]
	if ok {
		terminateJob.Call(uintptr(job), 1)
	}
	jobsMu.Unlock()
	if ok {
		return
	}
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
