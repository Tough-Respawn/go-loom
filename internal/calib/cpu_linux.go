package calib

// physicalCores : cœurs physiques lus dans /sys ; 0 si illisible.
func physicalCores() int { return coresFromSys("/sys/devices/system/cpu") }
