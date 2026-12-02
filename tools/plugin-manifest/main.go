// 命令 plugin-manifest 是插件的构建期签名工具链（T-3-007）。
//
//	-keygen  生成 ed25519 密钥对：私钥写文件（0600、不入库），公钥打印
//	-sign    读源清单 build/plugins.json，算摘要、规范化、签名，产出三件套
//	-verify  拿 plugins.pub 的公钥验 plugins.sig 与清单是否匹配（部署前自检）
//
// 规范化与运行时一致：只含 `schema` 与 `plugins`，`plugins` 按 id 升序。
// 这里独立实现一遍而不是引用 pluginhost：签名方与验证方各自实现，任一方漂移都会在
// `-verify` 或启动时立刻暴露，而不是被同一份代码同时改错。
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"

	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/jakylee/hornet-harness-plus/internal/basecopy/l1/pluginsignature"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const schema = "hornet-plugin-manifest/1"

type entry struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Order   int    `json:"order"`
	Digest  string `json:"digest"`
}

type manifest struct {
	Schema  string  `json:"schema"`
	KeyID   string  `json:"key_id"`
	Plugins []entry `json:"plugins"`
}

func digest(id, version string) string {
	// 与运行时 pluginhost.Digest 同口径：都交给底座 pluginsignature（A-07）。
	// 这里曾经自己写了一遍 sha256——工具签出来的 digest 和底座算出来的不一样，
	// 运行时验不过，却还能"签名与清单一致"，问题只会推迟到端到端才炸。
	return pluginsignature.ContentDigest(id + "@" + version)
}

func canonical(plugins []entry) ([]byte, error) {
	cp := make([]entry, len(plugins))
	copy(cp, plugins)
	sort.Slice(cp, func(i, j int) bool { return cp[i].ID < cp[j].ID })
	return json.Marshal(struct {
		Schema  string  `json:"schema"`
		Plugins []entry `json:"plugins"`
	}{Schema: schema, Plugins: cp})
}

func keyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "ed25519:" + hex.EncodeToString(sum[:8])
}

func main() {
	keygen := flag.Bool("keygen", false, "生成密钥对")
	keyPath := flag.String("key", "plugin-host.key", "私钥路径（不入库）")
	inPath := flag.String("in", "build/plugins.json", "源清单")
	outDir := flag.String("out", "build", "产物目录")
	verify := flag.Bool("verify", false, "验证现有产物")
	flag.Parse()

	if *keygen {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		must(err)
		must(os.WriteFile(*keyPath, []byte(base64.StdEncoding.EncodeToString(priv)+"\n"), 0o600))
		fmt.Printf("私钥已写入 %s（0600，勿入库）\nkey_id=%s\n公钥=%s\n", *keyPath, keyID(pub), hex.EncodeToString(pub))
		return
	}
	if *verify {
		must(verifyOut(*outDir))
		fmt.Println("签名与清单一致。")
		return
	}
	must(sign(*inPath, *keyPath, *outDir))
	fmt.Println("已产出 plugins.signed.json / plugins.sig / plugins.pub")
}

func sign(inPath, keyPath, outDir string) error {
	priv, err := readPriv(keyPath)
	if err != nil {
		return err
	}
	pub := priv.Public().(ed25519.PublicKey)
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	var src manifest
	if err := json.Unmarshal(raw, &src); err != nil {
		return fmt.Errorf("源清单不可解: %w", err)
	}
	if src.Schema != "" && src.Schema != schema {
		return fmt.Errorf("源清单 schema=%q，应为 %q", src.Schema, schema)
	}
	seen := map[string]bool{}
	for i := range src.Plugins {
		p := &src.Plugins[i]
		if strings.TrimSpace(p.ID) == "" {
			return fmt.Errorf("第 %d 项缺 id", i)
		}
		if seen[p.ID] {
			return fmt.Errorf("id=%q 重复", p.ID)
		}
		seen[p.ID] = true
		p.Digest = digest(p.ID, p.Version)
	}
	payload, err := canonical(src.Plugins)
	if err != nil {
		return err
	}
	sig := ed25519.Sign(priv, payload)
	out, err := json.MarshalIndent(manifest{Schema: schema, KeyID: keyID(pub), Plugins: src.Plugins}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "plugins.signed.json"), append(out, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "plugins.sig"), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, "plugins.pub"), []byte(keyID(pub)+" "+hex.EncodeToString(pub)+"\n"), 0o644)
}

func verifyOut(outDir string) error {
	mraw, err := os.ReadFile(filepath.Join(outDir, "plugins.signed.json"))
	if err != nil {
		return err
	}
	sraw, err := os.ReadFile(filepath.Join(outDir, "plugins.sig"))
	if err != nil {
		return err
	}
	praw, err := os.ReadFile(filepath.Join(outDir, "plugins.pub"))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(praw))
	if len(fields) != 2 {
		return fmt.Errorf("plugins.pub 形态不对，应为「key_id 公钥十六进制」")
	}
	pubHex, err := hex.DecodeString(fields[1])
	if err != nil || len(pubHex) != ed25519.PublicKeySize {
		return fmt.Errorf("公钥不可用")
	}
	var m manifest
	if err := json.Unmarshal(mraw, &m); err != nil {
		return fmt.Errorf("清单不可解: %w", err)
	}
	if m.KeyID != fields[0] {
		return fmt.Errorf("清单 key_id=%q 与公钥表 %q 不符", m.KeyID, fields[0])
	}
	payload, err := canonical(m.Plugins)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sraw)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("签名形态不对")
	}
	if !ed25519.Verify(ed25519.PublicKey(pubHex), payload, sig) {
		return fmt.Errorf("签名校验失败（清单被改过或密钥不匹配）")
	}
	for _, p := range m.Plugins {
		if p.Digest != digest(p.ID, p.Version) {
			return fmt.Errorf("id=%q 的摘要与 id@version 不匹配", p.ID)
		}
	}
	return nil
}

func readPriv(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读私钥 %s 失败: %w", path, err)
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(b) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("私钥文件形态不对")
	}
	return ed25519.PrivateKey(b), nil
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "plugin-manifest:", err)
		os.Exit(1)
	}
}
