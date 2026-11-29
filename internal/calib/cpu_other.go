//go:build !windows && !linux

package calib

// physicalCores : non lus hors Windows et Linux ; l'appelant prend les logiques.
func physicalCores() int { return 0 }
