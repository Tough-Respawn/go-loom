package sysmon

import "testing"

// Relevé du 2026-12-16 (Radeon 860M, mémoire unifiée) : tailles DXGI, compteurs Windows.
func TestAdapterGPU(t *testing.T) {
	const luid = "luid_0x00000000_0x000141bf"
	a := adapter{Name: "AMD Radeon(TM) 860M Graphics", LUID: luid, DedicatedMB: 8192, SharedMB: 40597}
	use := counters{
		Dedicated: map[string]float64{"luid_0x00000000_0x000141BF_phys_0": 3084 << 20, "luid_0x00000000_0x00015FBD_phys_0": 999 << 20},
		Shared:    map[string]float64{"luid_0x00000000_0x000141BF_phys_0": 312 << 20},
		Engine: map[string]float64{ // une instance par processus et par moteur
			"pid_10_luid_0x00000000_0x000141BF_phys_0_eng_0_engtype_3D":        4,
			"pid_11_luid_0x00000000_0x000141BF_phys_0_eng_0_engtype_3D":        3,
			"pid_10_luid_0x00000000_0x000141BF_phys_0_eng_2_engtype_Compute 0": 61,
			"pid_12_luid_0x00000000_0x00015FBD_phys_0_eng_0_engtype_3D":        99, // autre carte
		},
	}
	g := a.gpu(use, 36000, 48789)
	if g.Name != a.Name || g.MemUsed != 3396 || g.MemTotal != 48789 || g.Util != 61 || !g.Shared {
		t.Fatalf("%+v", g)
	}
	// Libre : la part réservée, plus la part partagée que la RAM peut vraiment fournir.
	if g.MemFree == nil || *g.MemFree != (8192-3084)+36000 {
		t.Fatalf("libre, RAM large : %v", *g.MemFree)
	}
	if g = a.gpu(use, 2000, 48789); *g.MemFree != (8192-3084)+2000 {
		t.Fatalf("libre, RAM presque pleine : %v", *g.MemFree)
	}
	if g = a.gpu(use, 60000, 48789); *g.MemFree != (8192-3084)+(40597-312) {
		t.Fatalf("libre, plafond de la carte : %v", *g.MemFree)
	}
	use.Engine["pid_10_luid_0x00000000_0x000141BF_phys_0_eng_2_engtype_Compute 0"] = 130 // arrondis de Windows
	if g = a.gpu(use, 0, 48789); g.Util != 100 {
		t.Fatalf("activité : %g", g.Util)
	}
}

// Carte dédiée : llama.cpp n'annonce que sa mémoire ; la RAM partagée n'est pas de la VRAM.
func TestDedicatedAdapterGPU(t *testing.T) {
	a := adapter{Name: "Radeon RX", LUID: "luid_0x1_0x2", DedicatedMB: 4096, SharedMB: 32000}
	use := counters{Dedicated: map[string]float64{"luid_0x1_0x2_phys_0": 1000 << 20}, Shared: map[string]float64{"luid_0x1_0x2_phys_0": 500 << 20}}
	for _, llama := range []int{4080, 4352, 0} { // vu par llama.cpp, avec une petite fenêtre PCI, inconnu
		if g := a.gpu(use, 50000, llama); g.Shared || g.MemUsed != 1000 || g.MemTotal != 4096 || *g.MemFree != 3096 {
			t.Fatalf("llama.cpp à %d Mo : %+v libre %d", llama, g, *g.MemFree)
		}
	}
}

func TestPickAdapter(t *testing.T) {
	igpu, dgpu := adapter{Name: "i", DedicatedMB: 128, SharedMB: 16000}, adapter{Name: "d", DedicatedMB: 12288, SharedMB: 16000}
	if a := pickAdapter([]adapter{igpu, dgpu}); a == nil || a.Name != "d" {
		t.Fatalf("%+v", a)
	}
	if pickAdapter(nil) != nil || pickAdapter([]adapter{{Name: "virtuel"}}) != nil {
		t.Fatal("aucune carte avec de la mémoire : nil attendu")
	}
}
