//go:build windows

package tools

import "golang.org/x/sys/windows/registry"

// remoteDebuggingBlocked lit RemoteDebuggingAllowed dans les stratégies de la machine
// puis de l'utilisateur ; 0 dans l'une des deux bloque le pilotage.
func remoteDebuggingBlocked(exe string) bool {
	key := policyKey(exe)
	if key == "" {
		return false
	}
	for _, root := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		k, err := registry.OpenKey(root, `SOFTWARE\Policies\`+key, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		v, _, err := k.GetIntegerValue("RemoteDebuggingAllowed")
		k.Close()
		if err == nil && v == 0 {
			return true
		}
	}
	return false
}
