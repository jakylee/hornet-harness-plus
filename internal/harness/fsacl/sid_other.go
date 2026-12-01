//go:build !windows

package fsacl

// CurrentUserSID 在非 Windows 上不适用（权限由 mode 表达），返回空串。
func CurrentUserSID() (string, error) { return "", nil }
