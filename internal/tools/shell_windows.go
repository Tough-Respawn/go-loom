package tools

import (
	"context"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
	queryJob     = kernel32.NewProc("QueryInformationJobObject")

	jobsMu sync.Mutex
	jobs   = map[int]syscall.Handle{} // pid -> Job Object de l'arbre
)

// startTree démarre cmd et le rattache à un Job Object : killTree termine alors tout
// l'arbre d'un coup, même un descendant dont le parent vient de mourir (taskkill /T
// suit les PID parents et le manquait : le lanceur de Git Bash tué juste après le
// démarrage laissait son bash enfant, vécu en test de monitor sous charge).
// ponytail: rattaché juste après le démarrage ; un petit-enfant créé dans cet
// intervalle échapperait au job (taskkill /T reste le repli).
func startTree(cmd *exec.Cmd) error { return startInJob(cmd, false) }

// startTied : startTree, et le job tue l'arbre quand son dernier handle se ferme, donc
// quand go-loom meurt, plantage ou taskkill /F compris (DEP-02). Pour monitor et
// serve_and_check, déjà arrêtés à la fermeture normale (OUT-31, OUT-35) ; run_shell
// garde startTree : un programme qu'il lance en fond survit à go-loom.
func startTied(cmd *exec.Cmd) error { return startInJob(cmd, true) }

func startInJob(cmd *exec.Cmd, tied bool) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	r, _, _ := createJob.Call(0, 0)
	if r == 0 {
		return nil
	}
	job := syscall.Handle(r)
	if tied {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		// Échec : job ordinaire, killTree marche encore, seul l'arrêt forcé n'est pas suivi.
		windows.SetInformationJobObject(windows.Handle(job), windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	}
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

// activeProcesses compte les processus encore vivants du job (0 si la requête échoue).
func activeProcesses(job syscall.Handle) uint32 {
	var info struct { // JOBOBJECT_BASIC_ACCOUNTING_INFORMATION
		times                                    [4]int64
		pageFaults, total, active, terminatedCnt uint32
	}
	ok, _, _ := queryJob.Call(uintptr(job), 1, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info), 0)
	if ok == 0 {
		return 0
	}
	return info.active
}

// waitTree attend la fin du processus et libère son job s'il est vide. Une descendance
// encore vivante (shell tué par Ctrl+C, lanceur qui a rendu la main) garde le job :
// killTree l'atteint encore, comme le groupe de processus POSIX.
// ponytail: job gardé tant que ces orphelins vivent si personne n'appelle killTree
// (run_shell qui laisse un processus en fond) ; une poignée par cas.
func waitTree(cmd *exec.Cmd) error {
	err := cmd.Wait()
	jobsMu.Lock()
	if job, ok := jobs[cmd.Process.Pid]; ok && activeProcesses(job) == 0 {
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
		syscall.CloseHandle(job)
		delete(jobs, cmd.Process.Pid)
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
