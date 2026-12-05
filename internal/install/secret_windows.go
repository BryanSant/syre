//go:build windows

package install

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// restrictFile replaces path's DACL with a protected (non-inherited) one granting full
// control to SYSTEM and the current user only.
func restrictFile(path string) error {
	user, err := currentUserSID()
	if err != nil {
		return err
	}
	return setProtectedDACL(path, userFileSDDL(user))
}

// userFileSDDL is the DACL of a per-user secret file: SYSTEM and the owner, full
// control. "P" protects it from inheriting the parent's ACEs.
func userFileSDDL(owner string) string {
	return "D:P(A;;FA;;;SY)(A;;FA;;;" + owner + ")"
}

// serviceDirSDDL is the DACL of the service log directory: SYSTEM and Administrators
// full control, the service account modify (0x1301bf), inherited by files.
func serviceDirSDDL(account string) string {
	return "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;" + account + ")"
}

func setProtectedDACL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("parse SDDL: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read DACL: %w", err)
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
}

// currentUserSID returns the SID string of the user running this process.
func currentUserSID() (string, error) {
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("current user SID: %w", err)
	}
	return tu.User.Sid.String(), nil
}

// CheckPrivate reports an error unless path's DACL grants access to SYSTEM and the
// current user only (what restrictFile and RestrictDir set, inherited or not).
func CheckPrivate(path string) error {
	user, err := currentUserSID()
	if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read security of %s: %w", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("%s has no DACL: anyone can access it", path)
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return fmt.Errorf("read ACE %d of %s: %w", i, path, err)
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if sid.IsWellKnown(windows.WinLocalSystemSid) || sid.String() == user {
				continue
			}
		}
		return fmt.Errorf("%s is not private: %s", path, sd.String())
	}
	return nil
}

// RestrictDir replaces dir's DACL with a protected one granting SYSTEM and the current
// user full control, inherited by everything created in it.
func RestrictDir(dir string) error {
	user, err := currentUserSID()
	if err != nil {
		return err
	}
	return setProtectedDACL(dir, "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;"+user+")")
}
