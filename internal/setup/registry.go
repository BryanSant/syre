package setup

import "sort"

// Registry is the current user's registry hive (HKCU), for the Apps & features entry
// and the user Path on Windows.
type Registry interface {
	// Values reads a key's values (strings and uint32 DWORDs); ok is false when the key
	// does not exist.
	Values(key string) (vals map[string]any, ok bool, err error)
	// SetValues creates key and writes vals (string as REG_SZ, uint32 as REG_DWORD).
	SetValues(key string, vals map[string]any) error
	// DeleteKey removes key; a missing key is not an error.
	DeleteKey(key string) error
	// UserPath reads HKCU\Environment\Path ("" when unset).
	UserPath() (string, error)
	// SetUserPath writes it (REG_EXPAND_SZ) and tells running programs.
	SetUserPath(string) error
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
