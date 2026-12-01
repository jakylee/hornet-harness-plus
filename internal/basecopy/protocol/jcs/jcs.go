// Package jcs 实现 RFC 8785 JSON Canonicalization Scheme 的编解码口径，
// 作为 `transcript_hash`、签名输入与三类 root 的唯一规范化输入（《权威方案》§7.3、§6.2）。
//
// 覆盖范围（P2.2 起全量口径）：
//   - 对象键按 UTF-16 码元序排序（§3.2.3）；
//   - 字符串按 §3.2.2.2 转义，孤立代理项（lone surrogate）按 §3.2.2.2 Note **报错**；
//   - 数字按 ECMA-262 §7.1.12.1（含 Note 2）序列化，覆盖全部有限双精度值；
//     NaN 与 ±Infinity 不在 JSON 取值域内，出现即返回 `ErrNumberUnsupported`，**不得静默改写**。
//
// 与 RFC 8785 附录 B 表 1 的全 26 行逐条比对由 `contract/vectors/jcs/numbers.json`
// 与 `tools/conformance -run A|B` 的 `jcs` 面承担，不在源码内手写期望值（C26）。
//
// 已知不在本包判定的边界（不得据此宣称"已覆盖 RFC 全量"）：
//   - `Canonicalize`（强类型入参）由 `encoding/json` 编码，非法 UTF-8 已被替换为 U+FFFD，
//     故孤立代理项只在 `CanonicalizeJSON`（协议入口，入参为 JSON 文本）上判定；
//   - 重复成员名的语义 RFC 8785 未强制，本实现取"末次出现胜出"（与 ECMAScript `JSON.parse` 一致）。
//
// 独立性要求：第二实现（Rust）必须使用独立 JCS 库，不得引用本包（`decisions.md#D-006`、S16）。
package jcs

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// ErrNumberUnsupported 表示数字不在 JSON 取值域内（NaN / ±Infinity）。
var ErrNumberUnsupported = errors.New("jcs: 数字不在 JSON 取值域内（NaN/Infinity）")

// ErrLoneSurrogate 表示字符串含孤立代理项（RFC 8785 §3.2.2.2 Note 要求报错）。
var ErrLoneSurrogate = errors.New("jcs: 字符串含孤立代理项")

// Canonicalize 把任意 JSON 可编码值规范化为 RFC 8785 字节串。
// 输入先经 encoding/json 编码再以 UseNumber 解析，保证数字文本不丢精度。
func Canonicalize(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("jcs: 编码失败: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, fmt.Errorf("jcs: 解析失败: %w", err)
	}
	var sb strings.Builder
	if err := write(&sb, tree); err != nil {
		return nil, err
	}
	return []byte(sb.String()), nil
}

// CanonicalizeJSON 对已经是 JSON 的字节串做规范化；非法 JSON 或孤立代理项直接报错。
func CanonicalizeJSON(raw []byte) ([]byte, error) {
	if err := checkEscapedSurrogates(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, fmt.Errorf("jcs: 解析失败: %w", err)
	}
	var sb strings.Builder
	if err := write(&sb, tree); err != nil {
		return nil, err
	}
	return []byte(sb.String()), nil
}

// Hash 返回规范化字节串的 SHA-256。
func Hash(v any) ([32]byte, error) {
	canon, err := Canonicalize(v)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(canon), nil
}

func write(sb *strings.Builder, v any) error {
	switch x := v.(type) {
	case nil:
		sb.WriteString("null")
	case bool:
		if x {
			sb.WriteString("true")
		} else {
			sb.WriteString("false")
		}
	case string:
		writeString(sb, x)
	case json.Number:
		n, err := formatNumber(string(x))
		if err != nil {
			return err
		}
		sb.WriteString(n)
	case float64:
		n, err := FormatFloat(x)
		if err != nil {
			return err
		}
		sb.WriteString(n)
	case []any:
		sb.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				sb.WriteByte(',')
			}
			if err := write(sb, e); err != nil {
				return err
			}
		}
		sb.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sortByUTF16(keys)
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			writeString(sb, k)
			sb.WriteByte(':')
			if err := write(sb, x[k]); err != nil {
				return err
			}
		}
		sb.WriteByte('}')
	default:
		return fmt.Errorf("jcs: 不支持的类型 %T", v)
	}
	return nil
}

// writeString 按 RFC 8785 转义：只转义 `"`、`\` 与 U+0000–U+001F，其余字符原样输出。
func writeString(sb *strings.Builder, s string) {
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			sb.WriteString(`\"`)
		case '\\':
			sb.WriteString(`\\`)
		case '\b':
			sb.WriteString(`\b`)
		case '\f':
			sb.WriteString(`\f`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if r < 0x20 {
				sb.WriteString(fmt.Sprintf(`\u%04x`, r))
				continue
			}
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
}

// sortByUTF16 按 UTF-16 码元序排序键（RFC 8785 §3.2.3 要求）。
func sortByUTF16(keys []string) {
	sort.SliceStable(keys, func(i, j int) bool {
		return lessUTF16(keys[i], keys[j])
	})
}

func lessUTF16(a, b string) bool {
	ua := utf16.Encode([]rune(a))
	ub := utf16.Encode([]rune(b))
	n := len(ua)
	if len(ub) < n {
		n = len(ub)
	}
	for i := 0; i < n; i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// formatNumber 把 JSON 数字文本按 ECMAScript 口径重排（先按双精度取值，再最短往返输出）。
func formatNumber(text string) (string, error) {
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			// 1e400 一类：ECMAScript 取 ±Infinity，而 JSON 不允许，因此按越界拒绝。
			return "", ErrNumberUnsupported
		}
		return "", fmt.Errorf("jcs: 数字解析失败 %q: %w", text, err)
	}
	return FormatFloat(f)
}

// FormatFloat 按 ECMA-262 §7.1.12.1（含 Note 2）把双精度值序列化为 JSON 数字文本。
//
// 拆成三步：① 取最短往返十进制数字串 `digits`（Go 的 -1 精度格式与 ECMAScript
// 取同一组数字）；② 记 `n` 使值 = 0.digits × 10^n；③ 按 §7.1.12.1 的五种布局落位。
func FormatFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", ErrNumberUnsupported
	}
	if f == 0 {
		// -0 与 0 同形（RFC 8785 附录 B：8000000000000000 → 0）。
		return "0", nil
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	mant, expPart, ok := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
	if !ok {
		return "", fmt.Errorf("jcs: 指数缺失: %s", mant)
	}
	exp, err := strconv.Atoi(expPart)
	if err != nil {
		return "", fmt.Errorf("jcs: 指数解析失败 %q: %w", expPart, err)
	}
	digits := strings.Replace(mant, ".", "", 1)
	k := len(digits) // 有效数字个数
	n := exp + 1     // 小数点位置：0.(digits) × 10^n

	switch {
	case k <= n && n <= 21:
		// 整值且位数不超过 21：补零成整数形态（295147905179352830000）。
		return sign + digits + strings.Repeat("0", n-k), nil
	case 0 < n && n <= 21:
		// 小数点落在有效数字内部（333333333.3333332）。
		return sign + digits[:n] + "." + digits[n:], nil
	case -6 < n && n <= 0:
		// 小数点落在首位之前且不超过 6 个前导零（0.000001 / 0.002）。
		return sign + "0." + strings.Repeat("0", -n) + digits, nil
	}

	// 其余走指数形态：e 后为单字母指数，正数带 `+`（1e+30 / 5e-324）。
	e := n - 1
	esign := "+"
	if e < 0 {
		esign = "-"
		e = -e
	}
	if k == 1 {
		return sign + digits + "e" + esign + strconv.Itoa(e), nil
	}
	return sign + digits[:1] + "." + digits[1:] + "e" + esign + strconv.Itoa(e), nil
}

// checkEscapedSurrogates 拒绝 JSON 文本中的孤立代理项转义（RFC 8785 §3.2.2.2 Note）。
//
// 必要性：Go 的 `encoding/json` 会把 `"\ud800"` 静默替换成 U+FFFD，与 RFC 的
// "MUST terminate with an appropriate error" 相悖；孤立代理项会破坏签名可复现性。
// 只检查字符串内的 `\uXXXX`；截断或非法转义留给 decoder 报错。
func checkEscapedSurrogates(raw []byte) error {
	inStr := false
	for i := 0; i < len(raw); {
		c := raw[i]
		if !inStr {
			if c == '"' {
				inStr = true
			}
			i++
			continue
		}
		switch c {
		case '"':
			inStr = false
			i++
		case '\\':
			if i+1 >= len(raw) {
				return nil
			}
			if raw[i+1] != 'u' {
				i += 2
				continue
			}
			hi, ok := readHex4(raw, i+2)
			if !ok {
				return nil
			}
			switch {
			case hi >= 0xD800 && hi <= 0xDBFF:
				// 高位代理必须紧跟低位代理转义。
				if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
					return fmt.Errorf("%w：\\u%04x 后缺低位代理", ErrLoneSurrogate, hi)
				}
				lo, ok := readHex4(raw, i+8)
				if !ok || lo < 0xDC00 || lo > 0xDFFF {
					return fmt.Errorf("%w：\\u%04x 后缺低位代理", ErrLoneSurrogate, hi)
				}
				i += 12
			case hi >= 0xDC00 && hi <= 0xDFFF:
				return fmt.Errorf("%w：\\u%04x 为低位代理", ErrLoneSurrogate, hi)
			default:
				i += 6
			}
		default:
			i++
		}
	}
	return nil
}

// readHex4 读取 `\uXXXX` 的 4 位十六进制；不足 4 位或含非十六进制字符时返回 false。
func readHex4(raw []byte, at int) (uint16, bool) {
	if at+4 > len(raw) {
		return 0, false
	}
	var v uint16
	for _, c := range raw[at : at+4] {
		var d uint16
		switch {
		case c >= '0' && c <= '9':
			d = uint16(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint16(c-'A') + 10
		default:
			return 0, false
		}
		v = v*16 + d
	}
	return v, true
}
