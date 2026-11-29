package runtime

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32     = syscall.NewLazyDLL("kernel32.dll")
	createJob    = kernel32.NewProc("CreateJobObjectW")
	setJobInfo   = kernel32.NewProc("SetInformationJobObject")
	assignJob    = kernel32.NewProc("AssignProcessToJobObject")
	terminateJob = kernel32.NewProc("TerminateJobObject")
	setExecState = kernel32.NewProc("SetThreadExecutionState")
)

// JOBOBJECT_EXTENDED_LIMIT_INFORMATION (classe 9), disposition x64.
type jobLimits struct {
	PerProcessUserTimeLimit, PerJobUserTimeLimit int64
	LimitFlags                                   uint32
	MinimumWorkingSetSize, MaximumWorkingSetSize uintptr
	ActiveProcessLimit                           uint32
	Affinity                                     uintptr
	PriorityClass, SchedulingClass               uint32
	IO                                           [6]uint64
	ProcessMemoryLimit, JobMemoryLimit           uintptr
	PeakProcessMemoryUsed, PeakJobMemoryUsed     uintptr
}

func sysAttr(*exec.Cmd) {}

// tree est le Job Object d'un llama-server : JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE tue
// le processus et ses descendants quand le dernier handle se ferme, donc quand
// go-loom meurt, plantage ou taskkill /F compris (MOD-09).
//
// ponytail: le processus est rattaché juste après son démarrage ; un petit-enfant
// créé dans cet intervalle échapperait au job (llama-server n'en crée pas).
type tree struct {
	mu  sync.Mutex
	job syscall.Handle
}

func attach(p *os.Process) (*tree, error) {
	r, _, err := createJob.Call(0, 0)
	if r == 0 {
		return nil, err
	}
	job := syscall.Handle(r)
	info := jobLimits{LimitFlags: 0x2000} // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if r, _, err := setJobInfo.Call(uintptr(job), 9, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); r == 0 {
		syscall.CloseHandle(job)
		return nil, err
	}
	h, err := syscall.OpenProcess(0x0100|0x0001, false, uint32(p.Pid)) // SET_QUOTA | TERMINATE
	if err != nil {
		syscall.CloseHandle(job)
		return nil, err
	}
	defer syscall.CloseHandle(h)
	if r, _, err := assignJob.Call(uintptr(job), uintptr(h)); r == 0 {
		syscall.CloseHandle(job)
		return nil, err
	}
	return &tree{job: job}, nil
}

// kill termine tout le job (l'arbre), sinon le seul processus.
func (t *tree) kill(p *os.Process, _ <-chan struct{}) {
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.job != 0 {
			terminateJob.Call(uintptr(t.job), 1)
			return
		}
	}
	p.Kill()
}

func (t *tree) close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		syscall.CloseHandle(t.job)
		t.job = 0
	}
}

// keepAwake : ES_CONTINUOUS | ES_SYSTEM_REQUIRED, ou ES_CONTINUOUS seul (MOD-47).
func keepAwake(on bool) {
	flags := uintptr(0x80000000)
	if on {
		flags |= 0x1
	}
	setExecState.Call(flags)
}
