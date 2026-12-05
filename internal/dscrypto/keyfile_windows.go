//go:build windows

package dscrypto

import (
	"fmt"
	"os/user"
	"runtime"

	"golang.org/x/sys/windows"
)

// secureKeyFile replaces the inherited DACL with one explicit entry granting
// the current user full control. os.Chmod cannot do this on Windows: it only
// toggles the read-only attribute, leaving the key readable by other local
// accounts that inherited access to the parent directory.
func secureKeyFile(path string) error {
	u, err := user.Current()
	if err != nil {
		return fmt.Errorf("dscrypto: resolve current user: %w", err)
	}
	sid, err := windows.StringToSid(u.Uid)
	if err != nil {
		return fmt.Errorf("dscrypto: parse user SID: %w", err)
	}
	var pinner runtime.Pinner
	pinner.Pin(sid)
	defer pinner.Unpin()

	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("dscrypto: build key file ACL: %w", err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil); err != nil {
		return fmt.Errorf("dscrypto: restrict key file ACL: %w", err)
	}
	return nil
}
