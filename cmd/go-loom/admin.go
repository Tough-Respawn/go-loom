package main

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/Tough-Respawn/go-loom/internal/calib"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/install"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/sysmon"
	"github.com/Tough-Respawn/go-loom/internal/web"
)

// newAdmin branche l'administration des modèles et de la machine (WEB-47 à WEB-52) :
// veille llama.cpp (MOD-28), moniteur, /rebench (CAL-49, CAL-50), /add-model (CAL-51,
// CAL-52), montage à chaud.
func newAdmin(root string, cfg *config.Config, mgr *runtime.Manager, catalogue func(*config.Config) []web.Model, hold func() func()) *web.Admin {
	load := func() (*config.Config, error) { return config.Load(root) }
	current := func() *config.Config {
		if c, err := load(); err == nil {
			return c
		}
		return cfg
	}
	watch := (&llamacpp.GitHub{}).Watch(context.Background(), func() llamacpp.WatchConfig {
		c := current()
		return llamacpp.WatchConfig{Enabled: c.Server.UpdateCheck, Bin: c.Server.Bin, TrackPRs: c.Server.TrackPRs, RebuildHint: c.Server.RebuildHint}
	}, filepath.Join(root, "var", "cache", "llama_update.json"))
	hfc := &hf.Client{}
	return &web.Admin{
		Monitor: sysmon.New(func() int { return runtime.Detect(current().Server.Bin).TotalMB }),
		Root:    root, Manager: mgr, Watch: watch, Config: cfg, Load: load, Catalogue: catalogue,
		Calibrate: func(m config.Local, full bool, say func(string)) ([]string, func() error, error) {
			c := current()
			bin := m.ServerBin
			if bin == "" {
				bin = c.Server.Bin
			}
			o := calib.Options{Root: root, Model: m, Server: c.Server, HW: runtime.ForCalibration(runtime.Detect(bin), bin), LoadMode: runtime.LoadMode(bin),
				RAMTotalMB: runtime.RAMTotalMB(), Source: "/rebench", Say: say}
			if !full {
				// Mode rapide : placement et threads par llama-bench, livré avec llama-server ;
				// absent, la sonde llama-server compare les placements.
				o.Source, o.Quick, o.LlamaBench = "/rebench (rapide)", true, calib.FindLlamaBench(bin)
			}
			out := calib.Run(o)
			if out.Err != "" {
				return nil, nil, errors.New(out.Err)
			}
			if len(out.Changes) == 0 {
				return out.Verdict, nil, nil
			}
			return out.Verdict, func() error { return calib.Apply(o, out) }, nil
		},
		Add: func(string) web.Wizard {
			return install.NewWizard(install.WizardDeps{Config: current, HF: hfc, Hold: hold,
				ServerBin: func() string { return current().Server.Bin },
				Machine: func() install.Machine {
					c := current()
					hw := runtime.Detect(c.Server.Bin)
					vram := 0
					if hw.Discrete {
						vram = hw.TotalMB
					}
					return install.Machine{VRAMMB: vram, RAMMB: runtime.RAMTotalMB(), Margin: 6144, Context: max(16384, c.Server.Context), Slots: c.Server.NParallel, GPU: hw.GPU,
						Lazy: runtime.LoadMode(c.Server.Bin), Evaluations: filepath.Join(root, "var", "model-evaluations"), Env: install.EnvironmentKey(c.Server.Bin), MaxTokens: c.MaxTokens}
				}})
		},
	}
}
