package fsacl

// ACE 是一条 DACL 条目的可比较摘要（类型、继承标志、访问掩码、SID）。
type ACE struct {
	Type  byte
	Flags byte
	Mask  uint32
	SID   string
}
