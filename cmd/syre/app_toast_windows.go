package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	toast "git.sr.ht/~jackmordaunt/go-toast/v2"
	"git.sr.ht/~jackmordaunt/go-toast/v2/wintoast"
	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/winapp"
	"golang.org/x/sys/windows/registry"
)

// The Windows app's notifications: toasts under the AppUserModelID Syre.Syre, which the
// app registers under HKCU itself, with a COM activator, so a click on a toast reaches
// the app (and starts it, when it is not running: Windows runs the activator's
// command with -Embedding).

// toastActivator is the CLSID of the app's toast activator (INotificationActivationCallback).
const toastActivator = "{8C1F5B0E-4D2A-4E7B-9F31-6A2D0C5E7B94}"

// appSignIn is `syre open --json`, in this process, as the app runs it (SYRE_APP=1:
// it never starts the app). It starts the hub and syred when needed.
func appSignIn(ctx context.Context) (desktop.Link, error) {
	var out bytes.Buffer
	if err := runOpen(ctx, &out, openOptions{json: true}); err != nil {
		return desktop.Link{}, err
	}
	return desktop.ParseLink(out.Bytes())
}

// activatorCommand is the command Windows runs for a toast click while the app is not
// running (it appends -Embedding): the app for this home, under a headless console as
// the Start menu shortcut runs it.
func activatorCommand(exe, home string) string {
	args := []string{exe}
	args = append(args, syrehome.HomeArgs(home)...)
	args = append(args, "app")
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	conhost := filepath.Join(os.Getenv("SystemRoot"), "System32", "conhost.exe")
	if _, err := os.Stat(conhost); err != nil {
		return strings.Join(quoted, " ")
	}
	return syscall.EscapeArg(conhost) + " --headless " + strings.Join(quoted, " ")
}

// setupToasts registers the AppUserModelID and the activator, and starts the thread
// that shows toasts (WinRT, in the MTA; the UI thread is an STA).
func (a *app) setupToasts() {
	exe, err := os.Executable()
	if err != nil {
		a.logf("toasts: %v", err)
		return
	}
	aumid := `Software\Classes\AppUserModelId\` + setup.AppUserModelID
	for _, v := range []struct{ key, name, value string }{
		{aumid, "DisplayName", "Syre"},
		{aumid, "IconUri", a.ico},
		{aumid, "CustomActivator", toastActivator},
		{`Software\Classes\CLSID\` + toastActivator, "", "Syre"},
		{`Software\Classes\CLSID\` + toastActivator + `\LocalServer32`, "", activatorCommand(exe, a.home)},
	} {
		if err := setRegString(v.key, v.name, v.value); err != nil {
			a.logf("toasts: %v", err)
			return
		}
	}
	// go-toast's own registry writes find these values there and leave them; this
	// sets its activator CLSID.
	if err := toast.SetAppData(toast.AppData{AppID: setup.AppUserModelID, GUID: toastActivator}); err != nil {
		a.logf("toasts: %v", err)
	}
	toast.SetActivationCallback(func(args string, _ []toast.UserData) {
		a.post(func() { a.openInPage(args) })
	})
	// Register the activator now, not at the first toast: a click on a toast that
	// started the app must find it.
	var cookie uint32
	if hr, _, _ := procCoRegisterClassObject.Call(uintptr(unsafe.Pointer(wintoast.GUID_ImplNotificationActivationCallback)),
		uintptr(unsafe.Pointer(wintoast.ClassFactory)), clsctxLocalServer, regclsMultipleUse,
		uintptr(unsafe.Pointer(&cookie))); hr != 0 {
		a.logf("toasts: CoRegisterClassObject: %#x", hr)
	}
	a.toasts = make(chan desktop.Message, 16)
	go a.toastLoop()
}

func setRegString(key, name, value string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if have, _, err := k.GetStringValue(name); err == nil && have == value {
		return nil
	}
	return k.SetStringValue(name, value)
}

// Notify shows m as a toast (winapp.Host).
func (a *app) Notify(m desktop.Message) error {
	if a.toasts == nil {
		return nil
	}
	select {
	case a.toasts <- m:
	default:
		a.logf("toasts: dropped %q, too many at once", m.Title)
	}
	return nil
}

func (a *app) toastLoop() {
	// go-toast initializes WinRT once, on the thread of the first toast.
	runtime.LockOSThread()
	for m := range a.toasts {
		t := winapp.ToastFor(m)
		n := toast.Notification{
			AppID:               setup.AppUserModelID,
			Title:               t.Title,
			Body:                t.Body,
			ActivationArguments: t.Launch,
		}
		if err := n.Push(); err != nil {
			a.logf("toast: %v", err)
		}
	}
}
