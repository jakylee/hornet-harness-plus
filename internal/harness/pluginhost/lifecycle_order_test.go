package pluginhost

import "testing"

// 卸载序自检用的是底座 pluginlifecycle，这里固定它的判定口径：
// 严格逆序为真，任何换位为假，长度不等为假。
func TestUnloadOrderOK(t *testing.T) {
	load := []string{"memory.durable", "context.spill", "third.plugin"}

	if !unloadOrderOK(load, []string{"third.plugin", "context.spill", "memory.durable"}) {
		t.Fatal("严格逆序应判为 LIFO")
	}
	if unloadOrderOK(load, []string{"context.spill", "third.plugin", "memory.durable"}) {
		t.Fatal("换位的卸载序不应判为 LIFO")
	}
	if unloadOrderOK(load, []string{"third.plugin", "context.spill", "memory.durable", "extra"}) {
		t.Fatal("多卸一个不应判为 LIFO")
	}
	if !unloadOrderOK(nil, nil) {
		t.Fatal("空序列应判为 LIFO")
	}
}
