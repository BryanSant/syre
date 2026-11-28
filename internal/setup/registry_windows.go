//go:build windows

package setup

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// SystemRegistry is HKEY_CURRENT_USER.
func SystemRegistry() Registry { return hkcu{} }

type hkcu struct{}

func (hkcu) Values(key string) (map[string]any, bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer k.Close()
	names, err := k.ReadValueNames(-1)
	if err != nil {
		return nil, true, err
	}
	out := map[string]any{}
	for _, n := range names {
		if s, _, err := k.GetStringValue(n); err == nil {
			out[n] = s
		} else if d, _, err := k.GetIntegerValue(n); err == nil {
			out[n] = uint32(d)
		}
	}
	return out, true, nil
}

func (hkcu) SetValues(key string, vals map[string]any) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	for _, n := range sortedKeys(vals) {
		switch v := vals[n].(type) {
		case uint32:
			err = k.SetDWordValue(n, v)
		case string:
			err = k.SetStringValue(n, v)
		default:
			err = fmt.Errorf("registry value %s: unsupported type %T", n, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (hkcu) DeleteKey(key string) error {
	err := registry.DeleteKey(registry.CURRENT_USER, key)
	if err == nil || errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	return err
}

func (hkcu) UserPath() (string, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE)
	if err != nil {
		return "", err
	}
	defer k.Close()
	v, _, err := k.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return v, err
}

func (hkcu) SetUserPath(v string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.SetExpandStringValue("Path", v); err != nil {
		return err
	}
	broadcastEnvironmentChange()
	return nil
}

// broadcastEnvironmentChange tells Explorer (and so the terminals it starts next) that
// the environment changed, the way the System Properties dialog does.
func broadcastEnvironmentChange() {
	proc := windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")
	env, _ := syscall.UTF16PtrFromString("Environment")
	const hwndBroadcast, wmSettingChange, smtoAbortIfHung = 0xffff, 0x001A, 0x0002
	var result uintptr
	_, _, _ = proc.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(env)), smtoAbortIfHung, 5000, uintptr(unsafe.Pointer(&result)))
}
