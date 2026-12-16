package sysmon

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// GPU de toute marque : identité et tailles par DXGI, occupation et activité par les
// compteurs de performance de Windows, ceux du gestionnaire des tâches. Appels directs :
// la même lecture par PowerShell coûte 1,7 s.
var (
	dxgi               = windows.NewLazySystemDLL("dxgi.dll")
	createDXGIFactory1 = dxgi.NewProc("CreateDXGIFactory1")

	pdh                 = windows.NewLazySystemDLL("pdh.dll")
	pdhOpenQuery        = pdh.NewProc("PdhOpenQueryW")
	pdhAddEnglish       = pdh.NewProc("PdhAddEnglishCounterW") // noms anglais quelle que soit la langue de Windows
	pdhCollectQueryData = pdh.NewProc("PdhCollectQueryData")
	pdhCounterArray     = pdh.NewProc("PdhGetFormattedCounterArrayW")
)

// comObject : objet COM ; ses méthodes s'appellent par leur rang dans la table.
type comObject struct{ vtbl *[16]uintptr }

const (
	comRelease   = 2
	enumAdapters = 12 // IDXGIFactory1::EnumAdapters1
	getDesc      = 10 // IDXGIAdapter1::GetDesc1
)

// dxgiDesc : DXGI_ADAPTER_DESC1.
type dxgiDesc struct {
	Description                          [128]uint16
	Vendor, Device, SubSys, Revision     uint32
	DedicatedVideo, DedicatedSys, Shared uintptr
	LUIDLow                              uint32
	LUIDHigh                             int32
	Flags                                uint32
}

const dxgiSoftware = 2 // DXGI_ADAPTER_FLAG_SOFTWARE : rendu par le processeur

func listAdapters() []adapter {
	if createDXGIFactory1.Find() != nil {
		return nil
	}
	iid := windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	var factory *comObject
	if hr, _, _ := createDXGIFactory1.Call(uintptr(unsafe.Pointer(&iid)), uintptr(unsafe.Pointer(&factory))); int32(hr) < 0 || factory == nil {
		return nil
	}
	defer syscall.SyscallN(factory.vtbl[comRelease], uintptr(unsafe.Pointer(factory)))
	var out []adapter
	for i := uintptr(0); ; i++ {
		var a *comObject
		if hr, _, _ := syscall.SyscallN(factory.vtbl[enumAdapters], uintptr(unsafe.Pointer(factory)), i, uintptr(unsafe.Pointer(&a))); int32(hr) < 0 || a == nil {
			return out
		}
		var d dxgiDesc
		hr, _, _ := syscall.SyscallN(a.vtbl[getDesc], uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(&d)))
		syscall.SyscallN(a.vtbl[comRelease], uintptr(unsafe.Pointer(a)))
		if int32(hr) >= 0 && d.Flags&dxgiSoftware == 0 {
			out = append(out, adapter{Name: windows.UTF16ToString(d.Description[:]), LUID: fmt.Sprintf("luid_0x%08x_0x%08x", uint32(d.LUIDHigh), d.LUIDLow),
				DedicatedMB: int(d.DedicatedVideo >> 20), SharedMB: int(d.Shared >> 20)})
		}
	}
}

// gpuReader garde la carte et la requête de compteurs d'une lecture à l'autre : une
// activité se calcule entre deux relevés (la première vaut 0).
type gpuReader struct {
	llamaMB  func() int // mémoire du GPU vue par llama.cpp, demandée une fois
	totalMB  int
	opened   bool
	card     *adapter
	query    uintptr
	counters [3]uintptr
}

func (r *gpuReader) read(ramFreeMB int) *GPU {
	if !r.opened {
		r.opened = true
		if r.card = pickAdapter(listAdapters()); r.card == nil || pdhCounterArray.Find() != nil || pdhAddEnglish.Find() != nil {
			r.card = nil
			return nil
		}
		if st, _, _ := pdhOpenQuery.Call(0, 0, uintptr(unsafe.Pointer(&r.query))); st != 0 {
			r.card = nil
			return nil
		}
		for i, path := range []string{`\GPU Adapter Memory(*)\Dedicated Usage`, `\GPU Adapter Memory(*)\Shared Usage`, `\GPU Engine(*)\Utilization Percentage`} {
			p, _ := windows.UTF16PtrFromString(path)
			pdhAddEnglish.Call(r.query, uintptr(unsafe.Pointer(p)), 0, uintptr(unsafe.Pointer(&r.counters[i])))
		}
		r.totalMB = r.llamaMB()
	}
	if r.card == nil {
		return nil
	}
	if st, _, _ := pdhCollectQueryData.Call(r.query); st != 0 {
		return nil
	}
	c := counters{counterValues(r.counters[0]), counterValues(r.counters[1]), counterValues(r.counters[2])}
	if len(c.Dedicated) == 0 {
		return nil // compteurs absents : rien plutôt qu'une mémoire à 0
	}
	return r.card.gpu(c, ramFreeMB, r.totalMB)
}

// counterValues : valeurs par instance d'un compteur à joker. Le tampon reçoit des
// PDH_FMT_COUNTERVALUE_ITEM_W (nom, état, valeur : 24 octets) puis les noms ; il est lu
// par décalages, jamais typé en pointeurs Go.
func counterValues(counter uintptr) map[string]float64 {
	const (
		fmtDouble = 0x200 | 0x8000 // PDH_FMT_DOUBLE | PDH_FMT_NOCAP100
		moreData  = 0x800007D2
		words     = 3 // mots de 8 octets par élément
	)
	if counter == 0 {
		return nil
	}
	var size, n uint32
	var buf []uint64
	for range 4 { // des instances apparaissent entre la taille et la lecture
		var p uintptr
		if len(buf) > 0 {
			p = uintptr(unsafe.Pointer(&buf[0]))
		}
		st, _, _ := pdhCounterArray.Call(counter, fmtDouble, uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&n)), p)
		if st == 0 {
			break
		}
		if uint32(st) != moreData {
			return nil
		}
		size += 4096
		buf = make([]uint64, size/8+1)
		n = 0
	}
	if len(buf) == 0 || int(n)*words > len(buf) {
		return nil
	}
	base := uint64(uintptr(unsafe.Pointer(&buf[0])))
	text := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[0])), len(buf)*4)
	out := make(map[string]float64, n)
	for i := range int(n) {
		name, status, value := buf[i*words], uint32(buf[i*words+1]), buf[i*words+2]
		if off := (name - base) / 2; status <= 1 && name >= base && off < uint64(len(text)) { // PDH_CSTATUS_VALID_DATA, NEW_DATA
			out[windows.UTF16ToString(text[off:])] += *(*float64)(unsafe.Pointer(&value))
		}
	}
	return out
}
