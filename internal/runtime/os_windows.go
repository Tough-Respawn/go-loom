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

var (
	memStatus   = kernel32.NewProc("GlobalMemoryStatusEx")
	procMemInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
)

// memoryStatus rend (totale, disponible) en octets ; 0 si l'appel échoue.
func memoryStatus() (uint64, uint64) {
	var st struct {
		Length, MemoryLoad                 uint32
		TotalPhys, AvailPhys               uint64
		TotalPageFile, AvailPageFile       uint64
		TotalVirtual, AvailVirtual, AvailX uint64
	}
	st.Length = uint32(unsafe.Sizeof(st))
	if r, _, _ := memStatus.Call(uintptr(unsafe.Pointer(&st))); r == 0 {
		return 0, 0
	}
	return st.TotalPhys, st.AvailPhys
}

var consoleMode = kernel32.NewProc("GetConsoleMode")

// IsTerminal : f est une vraie console (NUL et les pipes n'en sont pas).
func IsTerminal(f *os.File) bool {
	var mode uint32
	r, _, _ := consoleMode.Call(f.Fd(), uintptr(unsafe.Pointer(&mode)))
	return r != 0
}

var (
	systemTimes = kernel32.NewProc("GetSystemTimes")
	diskFree    = kernel32.NewProc("GetDiskFreeSpaceExW")
)

// FreeDiskGB : espace libre du disque qui porte path, en Go entiers ; 0 si inconnu.
func FreeDiskGB(path string) int {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	var free uint64
	if r, _, _ := diskFree.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), 0, 0); r == 0 {
		return 0
	}
	return int(free >> 30)
}

// CPUTimes rend les temps processeur cumulés (inactif, total), en unités de 100 ns ;
// false si illisibles. Deux lectures donnent l'utilisation (MOD-46).
func CPUTimes() (idle, total uint64, ok bool) {
	var i, k, u syscall.Filetime
	if r, _, _ := systemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u))); r == 0 {
		return 0, 0, false
	}
	ft := func(f syscall.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return ft(i), ft(k) + ft(u), true // le temps noyau inclut l'inactif
}

// RAMTotalMB : RAM physique totale, 0 si inconnue.
func RAMTotalMB() int { t, _ := memoryStatus(); return int(t >> 20) }

// RAMAvailableMB : RAM physique disponible, 0 si inconnue.
func RAMAvailableMB() int { _, a := memoryStatus(); return int(a >> 20) }

// ProcessRSSMB : working set d'un processus, 0 si illisible.
func ProcessRSSMB(pid int) int {
	if pid <= 0 {
		return 0
	}
	h, err := syscall.OpenProcess(0x1000|0x0010, false, uint32(pid)) // QUERY_LIMITED_INFORMATION | VM_READ
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(h)
	var pmc struct {
		CB, PageFaultCount                                 uint32
		PeakWorkingSetSize, WorkingSetSize                 uintptr
		QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage       uintptr
		QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage uintptr
		PagefileUsage, PeakPagefileUsage                   uintptr
	}
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	if r, _, _ := procMemInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB)); r == 0 {
		return 0
	}
	return int(pmc.WorkingSetSize >> 20)
}
