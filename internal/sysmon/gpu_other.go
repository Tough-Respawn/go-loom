//go:build !windows

package sysmon

// ponytail: hors Windows, seules les cartes NVIDIA sont lues ; AMD sous Linux passerait
// par /sys/class/drm (mem_info_vram_used, gpu_busy_percent).
type gpuReader struct{ llamaMB func() int }

func (*gpuReader) read(int) *GPU { return nil }
