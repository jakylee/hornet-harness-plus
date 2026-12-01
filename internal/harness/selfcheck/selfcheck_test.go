package selfcheck

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, dir, name string, lines ...string) {
	t.Helper()
	body := ""
	for _, l := range lines {
		body += l + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("写 %s 失败: %v", name, err)
	}
}

func TestCleanDataHasNoFindings(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "audit.ndjson",
		`{"type":"turn/intent"}`,
		`{"type":"turn/result"}`,
		`{"type":"turn/intent"}`,
		`{"type":"turn/result"}`,
	)
	write(t, dir, "turns.ndjson",
		`{"intent_id":"i-1","turn_id":"t-i-1","reply_digest":"sha256:a"}`,
		`{"intent_id":"i-2","turn_id":"t-i-2","reply_digest":"sha256:b"}`,
	)
	write(t, dir, "reservations.ndjson",
		`{"intent_id":"i-1","turn_id":"t-i-1","provider":"llm.m1","call_index":0,"state":"reserved"}`,
		`{"intent_id":"i-1","turn_id":"t-i-1","provider":"llm.m1","call_index":0,"state":"settled","meter_turn_id":"t-i-1","meter_digest":"sha256:m1"}`,
		`{"intent_id":"i-2","turn_id":"t-i-2","provider":"llm.m1","call_index":0,"state":"refunded"}`,
	)
	write(t, dir, "meters.ndjson", `{"turn_id":"t-i-1","digest":"sha256:m1","amount":7}`)

	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("干净数据不应有差异: %s", rep.Text())
	}
	if rep.Reservations["settled"] != 1 || rep.Reservations["refunded"] != 1 || rep.MeterRows != 1 {
		t.Fatalf("计数不符: %+v", rep.Reservations)
	}
}

func TestSettledWithoutMeterRaisesIC04(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "audit.ndjson", `{"type":"turn/intent"}`, `{"type":"turn/result"}`)
	write(t, dir, "turns.ndjson", `{"intent_id":"i-1","turn_id":"t-i-1","reply_digest":"sha256:a"}`)
	write(t, dir, "reservations.ndjson",
		`{"intent_id":"i-1","turn_id":"t-i-1","provider":"llm.m1","call_index":0,"state":"settled","meter_turn_id":"t-i-1","meter_digest":"sha256:m1"}`,
	)
	write(t, dir, "meters.ndjson", `{"turn_id":"t-i-1","digest":"sha256:other"}`)

	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if rep.OK() {
		t.Fatal("settled 缺计量应报差异")
	}
	found := false
	for _, f := range rep.Findings {
		if f.Check == "IC-04" {
			found = true
			if f.Action == "" {
				t.Fatal("差异必须带处置口径（人工裁决），不得留空")
			}
		}
	}
	if !found {
		t.Fatalf("应报 IC-04: %s", rep.Text())
	}
}

func TestUnknownIsReportedNotRefunded(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "audit.ndjson", `{"type":"turn/intent"}`, `{"type":"turn/result"}`)
	write(t, dir, "turns.ndjson", `{"intent_id":"i-1","turn_id":"t-i-1","reply_digest":"sha256:a"}`)
	write(t, dir, "reservations.ndjson",
		`{"intent_id":"i-1","turn_id":"t-i-1","provider":"llm.m1","call_index":0,"state":"unknown"}`,
	)
	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Check != "RC-03" {
		t.Fatalf("unknown 应进 RC-03 清单: %s", rep.Text())
	}
	// 只检测：不得改写状态。
	raw, err := os.ReadFile(filepath.Join(dir, "reservations.ndjson"))
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if string(raw) == "" {
		t.Fatal("账本被清空")
	}
}

func TestUnpairedIntentsRaiseIC02(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "audit.ndjson", `{"type":"turn/intent"}`, `{"type":"turn/intent"}`, `{"type":"turn/result"}`)
	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("对账失败: %v", err)
	}
	if rep.OK() || rep.Findings[0].Check != "IC-02" {
		t.Fatalf("悬空 intent 应报 IC-02: %s", rep.Text())
	}
}

func TestMissingFilesTreatedAsEmpty(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "audit.ndjson", `{"type":"turn/intent"}`, `{"type":"turn/result"}`)
	rep, err := Run(dir)
	if err != nil {
		t.Fatalf("缺文件不应报错: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("无模型调用时不应有差异: %s", rep.Text())
	}
}
