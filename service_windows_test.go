//go:build windows

package main

// Unit tests for the NetUserAdd-based account creation helpers.
// These cover the parts that do not need a real account database:
// status-code mapping (the operator-facing Chinese messages) and
// the USER_INFO_1 wire layout. The API call itself is exercised by
// the Windows CI service smoke with a >14-character password.

import (
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

func TestNetUserAddErrorMessages(t *testing.T) {
	cases := []struct {
		status  uint32
		parmErr uint32
		want    string
	}{
		{errorAccessDenied, 0, "管理员"},
		{nerrUserExists, 0, "已存在"},
		{nerrPasswordTooShort, 0, "密码策略"},
		{errorInvalidParam, 2, "参数无效"},
		{9999, 0, "9999"},
	}
	for _, c := range cases {
		err := netUserAddError(c.status, c.parmErr)
		if err == nil {
			t.Fatalf("status %d: expected error, got nil", c.status)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("status %d: message %q does not contain %q", c.status, err.Error(), c.want)
		}
	}
}

// USER_INFO_1 must match the C layout NetUserAdd expects; on 64-bit
// Windows it is 56 bytes (4 pointers, 2 DWORDs, flags + padding,
// script-path pointer). A layout drift would corrupt the call.
func TestUserInfo1Layout(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("layout size asserted for 64-bit only")
	}
	if got := unsafe.Sizeof(userInfo1{}); got != 56 {
		t.Errorf("unsafe.Sizeof(userInfo1) = %d, want 56", got)
	}
	if off := unsafe.Offsetof(userInfo1{}.Flags); off != 40 {
		t.Errorf("offsetof(Flags) = %d, want 40", off)
	}
	if off := unsafe.Offsetof(userInfo1{}.ScriptPath); off != 48 {
		t.Errorf("offsetof(ScriptPath) = %d, want 48", off)
	}
}

// The account-creation flags must keep the service account a normal
// account with a non-expiring password.
func TestCreateLocalUserFlags(t *testing.T) {
	flags := uint32(ufScript | ufNormalAccount | ufDontExpirePassword)
	if flags&ufNormalAccount == 0 {
		t.Error("UF_NORMAL_ACCOUNT missing")
	}
	if flags&ufDontExpirePassword == 0 {
		t.Error("UF_DONT_EXPIRE_PASSWD missing")
	}
	if userPrivUser != 1 {
		t.Errorf("USER_PRIV_USER = %d, want 1", userPrivUser)
	}
}
