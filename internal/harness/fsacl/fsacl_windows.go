//go:build windows

package fsacl

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	advapi32 = syscall.NewLazyDLL("advapi32.dll")

	procConvertStringSD = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procSetFileSecurity = advapi32.NewProc("SetFileSecurityW")
	procGetFileSecurity = advapi32.NewProc("GetFileSecurityW")
	procGetSDAccess     = advapi32.NewProc("GetSecurityDescriptorDacl")
	procGetSDControl    = advapi32.NewProc("GetSecurityDescriptorControl")
	procGetAce          = advapi32.NewProc("GetAce")
	procLocalFree       = syscall.NewLazyDLL("kernel32.dll").NewProc("LocalFree")
)

const (
	sddlRevision1   = 1
	daclSecurityInf = 0x00000004
	// protectedDACLSecurityInfo 让新 DACL 标记为受保护：父目录的 ACE 不再继承进来。
	protectedDACLSecurityInfo = 0x80000000

	seDACLProtected = 0x1000

	// accessAllowedACEType 是 ACCESS_ALLOWED_ACE_TYPE。
	accessAllowedACEType = 0
)

// systemSID / adminsSID 是内置账户的固定 SID（不随界面语言变化）。
const (
	systemSID = "S-1-5-18"
	adminsSID = "S-1-5-32-544"
)

// HardenDir 给目录设显式受保护 DACL（OI/CI 继承给子对象）。
func HardenDir(path string) (Grants, error) { return harden(path, true) }

// HardenFile 给文件设显式受保护 DACL（文件没有子对象，不设继承位）。
func HardenFile(path string) (Grants, error) { return harden(path, false) }

// harden 用 SDDL 构造受保护 DACL 并写回对象，随后读回校验。
func harden(path string, dir bool) (Grants, error) {
	me, err := CurrentUserSID()
	if err != nil {
		return Grants{}, err
	}
	// 目录带 OI/CI 让新建子对象继承；文件不带（文件没有子对象）。
	flags := ""
	if dir {
		flags = "OICI"
	}
	sddl := fmt.Sprintf("D:P(A;%s;FA;;;SY)(A;%s;FA;;;BA)(A;%s;FA;;;%s)", flags, flags, flags, me)
	sd, err := sddlToSD(sddl)
	if err != nil {
		return Grants{}, fmt.Errorf("fsacl: 构造安全描述符失败（%s）: %w", path, err)
	}
	defer localFree(sd)

	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return Grants{}, fmt.Errorf("fsacl: 路径不可用（%s）: %w", path, err)
	}
	info := uint32(daclSecurityInf | protectedDACLSecurityInfo)
	if r1, _, e := procSetFileSecurity.Call(uintptr(unsafe.Pointer(p)), uintptr(info), sd); r1 == 0 {
		return Grants{}, fmt.Errorf("fsacl: 设置 DACL 失败（%s）: %w", path, e)
	}
	want := []string{me, systemSID, adminsSID}
	// 写后必读：设置成功不等于生效（继承位、被父级覆盖、权限不足都可能静默失败）。
	protected, aces, err := Inspect(path)
	if err != nil {
		return Grants{}, err
	}
	if !protected {
		return Grants{}, fmt.Errorf("fsacl: %s 的 DACL 仍未受保护（继承没切断）", path)
	}
	for _, sid := range want {
		if !hasAllow(aces, sid) {
			return Grants{}, fmt.Errorf("fsacl: %s 的 DACL 缺 %s 的完全控制 ACE", path, sid)
		}
	}
	return Grants{Path: path, SIDs: want, Protected: true}, nil
}

// hasAllow 判 ACE 列表里有没有某 SID 的允许 ACE。
func hasAllow(aces []ACE, sid string) bool {
	for _, a := range aces {
		if a.Type == accessAllowedACEType && a.SID == sid {
			return true
		}
	}
	return false
}

// CurrentUserSID 取当前进程令牌里的用户 SID（形如 `S-1-5-21-...`）。
//
// 导出是因为门禁要能独立断言「DACL 里有当前用户」——只用 Inspect 的话，
// 判据只能证明「有三条 ACE」，证明不了「其中一条是我」。
func CurrentUserSID() (string, error) {
	tok, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return "", fmt.Errorf("fsacl: 打开进程令牌失败: %w", err)
	}
	defer func() {
		// best-effort: 关闭令牌失败不影响本次语义
		_ = tok.Close()
	}()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("fsacl: 读令牌用户失败: %w", err)
	}
	if u == nil || u.User.Sid == nil {
		return "", fmt.Errorf("fsacl: 令牌里没有用户 SID")
	}
	return u.User.Sid.String()
}

// sddlToSD 把 SDDL 字符串转成自相对安全描述符（调用方负责 localFree）。
func sddlToSD(sddl string) (uintptr, error) {
	p, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return 0, err
	}
	var sd uintptr
	if r1, _, e := procConvertStringSD.Call(
		uintptr(unsafe.Pointer(p)), uintptr(sddlRevision1),
		uintptr(unsafe.Pointer(&sd)), 0,
	); r1 == 0 {
		return 0, e
	}
	if sd == 0 {
		return 0, fmt.Errorf("转换结果为空")
	}
	return sd, nil
}

func localFree(p uintptr) {
	if p == 0 {
		return
	}
	// best-effort: LocalFree 失败只多留一小块内存，不影响加固结果
	_, _, _ = procLocalFree.Call(p)
}

// Inspect 读回对象当前的 DACL：是否受保护 + 允许的 ACE 列表。
//
// 存在的意义是「断言事实」而不是「断言调用过」：门禁与单测都必须独立读到盘上的 ACL，
// 而不是相信写入函数返回了 nil。
func Inspect(path string) (protected bool, aces []ACE, err error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, nil, err
	}
	var need uint32
	// 第一次调用只为问长度：预期失败，错误码是 ERROR_INSUFFICIENT_BUFFER。
	_, _, _ = procGetFileSecurity.Call(
		uintptr(unsafe.Pointer(p)), uintptr(daclSecurityInf), 0, 0,
		uintptr(unsafe.Pointer(&need)),
	)
	if need == 0 {
		return false, nil, fmt.Errorf("fsacl: 读不到 %s 的安全描述符（不存在或缺权限）", path)
	}
	buf := make([]byte, need)
	sdp := unsafe.Pointer(&buf[0])
	if r1, _, e := procGetFileSecurity.Call(
		uintptr(unsafe.Pointer(p)), uintptr(daclSecurityInf),
		uintptr(sdp), uintptr(need),
		uintptr(unsafe.Pointer(&need)),
	); r1 == 0 {
		return false, nil, fmt.Errorf("fsacl: GetFileSecurity 失败（%s）: %w", path, e)
	}
	protected, aces, err = summarize(sdp)
	// buf 的地址被传给了 Win32：解析完成前不能被回收。
	runtime.KeepAlive(buf)
	return protected, aces, err
}

// summarize 解析安全描述符：控制位 + DACL 里每条 ACE 的类型/标志/掩码/SID。
//
// 全程用 `unsafe.Pointer` 而不是 `uintptr` 运算：`uintptr` 参与了算术就不再被 GC
// 当作指针，`go vet` 会按 "possible misuse of unsafe.Pointer" 拒绝（也确实可能误用）。
func summarize(sd unsafe.Pointer) (bool, []ACE, error) {
	var control uint16
	var rev uint32
	if r1, _, e := procGetSDControl.Call(uintptr(sd),
		uintptr(unsafe.Pointer(&control)), uintptr(unsafe.Pointer(&rev))); r1 == 0 {
		return false, nil, fmt.Errorf("fsacl: 读控制位失败: %w", e)
	}
	protected := control&seDACLProtected != 0

	var present int32
	var dacl unsafe.Pointer
	var deflt int32
	if r1, _, e := procGetSDAccess.Call(uintptr(sd),
		uintptr(unsafe.Pointer(&present)), uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&deflt))); r1 == 0 {
		return false, nil, fmt.Errorf("fsacl: 读 DACL 失败: %w", e)
	}
	if dacl == nil {
		return protected, nil, nil
	}
	// ACL 头：Revision(1) Sbz1(1) AclSize(2) AceCount(2) Sbz2(2)。
	count := *(*uint16)(unsafe.Add(dacl, 4))
	out := make([]ACE, 0, count)
	for i := uint16(0); i < count; i++ {
		var acep unsafe.Pointer
		if r1, _, e := procGetAce.Call(uintptr(dacl), uintptr(i),
			uintptr(unsafe.Pointer(&acep))); r1 == 0 {
			return false, nil, fmt.Errorf("fsacl: 取第 %d 条 ACE 失败: %w", i, e)
		}
		ac := (*accessAllowedACE)(acep)
		sid := (*syscall.SID)(unsafe.Pointer(&ac.SidStart))
		s, serr := sid.String()
		if serr != nil {
			return false, nil, fmt.Errorf("fsacl: 第 %d 条 ACE 的 SID 不可解析: %w", i, serr)
		}
		out = append(out, ACE{Type: ac.Type, Flags: ac.Flags, Mask: ac.Mask, SID: s})
	}
	return protected, out, nil
}

// accessAllowedACE 是 ACCESS_ALLOWED_ACE 的内存布局（Header + Mask + SidStart）。
type accessAllowedACE struct {
	Type     byte
	Flags    byte
	Size     uint16
	Mask     uint32
	SidStart uint32
}
