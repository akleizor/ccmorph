package shim

// Vendor, wallet and context rules adapted from yetone/magpie/internal/redact.
// MIT License, Copyright (c) 2026 yetone
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in all
// copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	maskRulesOnce       sync.Once
	vendorHeads         [128][]vendorRule
	slugRE              *regexp.Regexp
	hookRules           []maskRule
	additionalMaskRules []maskRule
	ibanLengths         map[string]int
	ibanHead            *regexp.Regexp
	protectedID         *regexp.Regexp
	metadataLabel       *regexp.Regexp
	phoneField          *regexp.Regexp
	phoneNameRE         *regexp.Regexp
	camelBoundary       *regexp.Regexp
	phoneIDCue          *regexp.Regexp
	phoneCount          *regexp.Regexp
	phoneProseCue       *regexp.Regexp
	phonePath           *regexp.Regexp
	currencyCue         *regexp.Regexp
)

// initMaskRules compiles the extended detection rules once on first masking use
// so non-masking ccmorph-core invocations (statusline, hooks, CLI verbs) pay
// zero startup regex compilation cost.
func initMaskRules() {
	maskRulesOnce.Do(func() {
		add := func(heads, suffix string, opaque bool) {
			re := regexp.MustCompile(`^(?:` + suffix + `)$`)
			for _, h := range strings.Fields(heads) {
				vendorHeads[h[0]] = append(vendorHeads[h[0]], vendorRule{h, re, opaque, strings.Contains(suffix, "/")})
			}
		}
		add("sk-ant-api03- sk-ant-", `[A-Za-z0-9_-]{20,}`, true)
		add("sk-proj- sk-svcacct-", `[A-Za-z0-9_-]{32,}`, true)
		add("sk-or-v1-", `[0-9a-fA-F]{64}`, false)
		add("sk-or- sk-", `[A-Za-z0-9_-]{32,}`, true)
		add("ghp_ gho_ ghu_ ghs_ ghr_", `[A-Za-z0-9]{36,}`, false)
		add("github_pat_ ops_", `[A-Za-z0-9_\-]{40,}`, true)
		add("glpat- glrt- gldt- glptt- glcbt- glft- glimt- glsoat- glffct- glagent- gloas-", `[A-Za-z0-9_-]{20,}`, true)
		add("AKIA ASIA", `[0-9A-Z]{16}`, false)
		add("AIza", `[A-Za-z0-9_-]{35}`, false)
		add("xoxb- xoxp- xoxa- xoxs- xoxr- xoxo-", `[A-Za-z0-9-]{10,}`, true)
		add("xoxe- xoxe.xoxb- xoxe.xoxp-", `[A-Za-z0-9-]{10,}`, true)
		add("xapp-", `[A-Za-z0-9-]{30,}`, true)
		add("sk_live_ rk_live_", `[A-Za-z0-9]{20,}`, false)
		add("whsec_ glc_", `[A-Za-z0-9_+/=-]{32,}`, true)
		add("SG.", `[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`, true)
		add("SK fc- shpat_ shpca_ shppa_ shpss_ key- mailgun-", `[0-9a-fA-F]{32}`, false)
		add("sk_ rubygems_", `[0-9a-fA-F]{48}`, false)
		add("dapi", `[0-9a-fA-F]{32}(?:-[0-9]+)?`, false)
		add("sbp_ e2b_ pul-", `[0-9a-fA-F]{40}`, false)
		add("doo_v1_ dor_v1_ sntryu_", `[0-9a-fA-F]{64}`, false)
		add("sk-lf- ms-", `[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}`, false)
		add("lsv2_pt_ lsv2_sk_", `[0-9a-fA-F]{32}_[0-9a-fA-F]{10}`, false)
		add("PMAK-", `[0-9a-fA-F]{24}-[0-9a-fA-F]{34}`, false)
		add("pplx- csk- lin_api_ lin_oauth_ ntn_", `[A-Za-z0-9]{40,}`, true)
		add("nvapi- jina_ tgp_v1_ fo1_ HRKU- phx_ phs_ sgp_", `[A-Za-z0-9_-]{40,}`, true)
		add("tvly- fw_ sb_secret_", `[A-Za-z0-9_-]{20,}`, true)
		add("hf_", `[A-Za-z0-9]{30,}`, false)
		add("npm_", `[A-Za-z0-9]{36}`, false)
		add("gsk_", `[A-Za-z0-9]{48,}`, true)
		add("r8_ figd_", `[A-Za-z0-9_-]{36,}`, true)
		add("dop_v1_ capi_ cfut_", `[0-9a-fA-F]{64}`, false)
		add("brv_ xkeysib-", `[A-Za-z0-9_-]{24,}`, true)
		add("pypi-", `[A-Za-z0-9_-]{50,}`, true)
		add("LTAI", `[A-Za-z0-9]{12,}`, true)
		add("AKID AKLT", `[A-Za-z0-9]{28,}`, true)
		add("AQ. hvs. hvb. hvr. dp.pt. dp.ct. dp.sa.", `[A-Za-z0-9_-]{24,}`, true)
		add("vcp_ vck_ vci_ vca_ vcr_ dckr_pat_ dckr_oat_ NRAK-", `[A-Za-z0-9_-]{24,}`, true)
		add("glsa_", `[A-Za-z0-9_-]{32}_[0-9a-fA-F]{8}`, true)
		add("bce-v3/ALTAK-", `[A-Za-z0-9]{10,}/[0-9a-fA-F]{40}`, true)
		add("ABSK fm2_ fm1r_ fm1a_ ATATT3", `[A-Za-z0-9_+/=-]{100,}`, true)
		add("bedrock-api-key- sntrys_", `[A-Za-z0-9_+/=-]{40,}`, true)
		add("pscale_tkn_ pscale_oauth_ pscale_pw_", `[A-Za-z0-9_-]{30,}`, true)

		slugRE = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[-_][a-z0-9]+)+$`)
		hookRules = []maskRule{
			{"TOKEN", regexp.MustCompile(hookURLStart + `hooks\.slack(?:-gov)?\.com/(?:services|workflows|triggers)/[A-Z0-9]+/[A-Z0-9]+/([A-Za-z0-9]{20,})`), nil, tokenEnd},
			{"TOKEN", regexp.MustCompile(hookURLStart + `discord(?:app)?\.com/api/(?:v[0-9]+/)?webhooks/[0-9]{15,22}/([A-Za-z0-9_-]{50,})`), nil, tokenEnd},
			{"TOKEN", regexp.MustCompile(hookURLStart + `open\.(?:feishu\.cn|larksuite\.com)/open-apis/bot/v[0-9]+/hook/([A-Za-z0-9-]{20,})`), nil, tokenEnd},
			{"TOKEN", regexp.MustCompile(hookURLStart + `oapi\.dingtalk\.com/robot/send\?(?:[a-z_]+=[^&#\s"']*&)*?access_token=([A-Za-z0-9]{40,})`), nil, tokenEnd},
			{"TOKEN", regexp.MustCompile(hookURLStart + `qyapi\.weixin\.qq\.com/cgi-bin/webhook/(?:send|upload_media)\?(?:[a-z_]+=[^&#\s"']*&)*?key=([A-Za-z0-9-]{20,})`), nil, tokenEnd},
			{"TOKEN", regexp.MustCompile(hookURLStart + `api\.telegram\.org/bot(` + telegramShape + `)`), nil, tokenEnd},
		}
		additionalMaskRules = []maskRule{
			{"TOKEN", regexp.MustCompile(`\b` + telegramShape), nil, tokenEdges},
			{"API_KEY", regexp.MustCompile(`\b[0-9a-fA-F]{32}\.[A-Za-z0-9]{16}`), zhipuValid, tokenEdges},
			{"SECRET", regexp.MustCompile(`\b(?:[5KL9c]` + base58Class + `{50,51}|[xyztuvYZUV]prv` + base58Class + `{107})\b`), bitcoinPrivate, tokenEdges},
			{"SECRET", regexp.MustCompile(`\b` + base58Class + `{64,88}\b`), func(v string) bool { return seedAndPublic(decodeBase58(v)) }, tokenEdges},
			{"SECRET", regexp.MustCompile(`\[\s*[0-9]{1,3}(?:\s*,\s*[0-9]{1,3}){63}\s*\]`), solanaArray, nil},
			{"SECRET", regexp.MustCompile(`\b(?:suiprivkey1[0-9a-z]{58}|nsec1[02-9ac-hj-np-z]{58}|AGE-SECRET-KEY-1[0-9A-Z]{58}|(?:ed25519|secp256k1)-priv-0x[0-9a-fA-F]{64}|secret-extended-key-(?:main|test)1[0-9a-z]{150,320})\b`), nil, tokenEdges},
			{"SECRET", regexp.MustCompile(`\bS[A-Z2-7]{55}\b`), stellarSeed, tokenEdges},
			{"SECRET", regexp.MustCompile(`(?i)(?:\bnew[ \t]+wallet\([ \t]*|(?:\b(?:[a-z0-9_]+[-_])?(?:private[ _-]?key|priv[ _-]?key|signer|deployer|mnemonic|signing[ _-]?key|wallet[ _-]?key|pk)|私[钥鑰])["']?(?:[ \t]*[:=：][ \t]*|[ \t]+(?:is[ \t]+)?|[ \t]*(?:是|为|為)[ \t]*))["']?((?:0x)?[0-9a-f]{64})\b`), nil, tokenEnd},
			{"ID", regexp.MustCompile(`\b[1-9][0-9]{5}(?:19|20)[0-9]{9}[0-9Xx]\b`), cnIDValid, notInNumber},
			{"PHONE", regexp.MustCompile(`\b1[3-9][0-9]{9}\b`), nil, barePhoneAt},
		}
		ibanLengths = map[string]int{}
		for _, c := range strings.Fields(`AD24 AE23 AL28 AT20 AZ28 BA20 BE16 BG22 BH22 BI27 BR29 BY28
CH21 CR22 CY28 CZ24 DE22 DJ27 DK18 DO28 EE20 EG29 ES24 FI18 AX18 FK18 FO18 FR27 GF27 GP27 MQ27 RE27 PF27 TF27 YT27 NC27
BL27 MF27 PM27 WF27 GB22 IM22 JE22 GG22 GE22 GI23 GL18 GR27 GT28 HN28 HR21 HU28 IE22 IL23 IQ23 IS26 IT27 JO30 KW30 KZ20
LB28 LC32 LI21 LT20 LU20 LV21 LY25 MC27 MD24 ME22 MK19 MN20 MR27 MT31 MU30 NI28 NL18 NO15 OM23 PK24 PL28 PS29 PT25 QA29
RO24 RS22 RU33 SA24 SC31 SD18 SE24 SI19 SK24 SM27 SO23 ST25 SV28 TL23 TN24 TR26 UA29 VA22 VG24 XK20 YE30`) {
			ibanLengths[c[:2]] = int(c[2]-'0')*10 + int(c[3]-'0')
		}
		ibanHead = regexp.MustCompile(`\b[A-Za-z]{2}[0-9]{2}`)
		protectedID = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|(?:0x)?[0-9a-f]{32,})\b`)
		metadataLabel = regexp.MustCompile(`(?i)(?:^|[_.-])(?:hash|digest|checksum|sha[0-9]*|fingerprint|uuid|guid|cursor|idempotency|cache|element[_-]token|(?:next|prev|page|continuation)[_-]token)(?:$|[_.-])`)
		phoneField = regexp.MustCompile(`([\pL\pN_.-]+)["']?\s*[:=：]\s*["']?$`)
		phoneNameRE = regexp.MustCompile(`(?i)(?:^|[_.-])(?:phone|phones|mobile|mobiles|tel|telephone|cell|cellphone|contact|contacts|whatsapp|sms|msisdn|fax)(?:$|[_.-])|手机|手機|电话|電話`)
		camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
		phoneIDCue = regexp.MustCompile(`(?i)(?:\b(?:order|id|uid|no\.?|number|ticket|invoice|trace|span|req|request|build|run|job|task|commit|session|inode|offset|seq|pid|tweet|item|sku|tx|txn|block|isbn|nonce|seed)|#|订单号?|訂單號?|单号|單號|编号|編號|流水号|流水號|工单号?|工單號?|运单号|交易号|序号|账单号|批次号)(?:[ \t]*(?:是|为|為))?[ \t("'“「_-]*$`)
		phoneCount = regexp.MustCompile(`(?i)^[ \t]*(?:%|条|條|个|個|次|元|字节|毫秒|纳秒|微秒|秒|行|笔|万|亿|(?:ns|us|µs|ms|s|secs?|seconds?|mins?|minutes?|hours?|hrs|b|bytes?|[kmgt]i?b|bits?|tokens?|rows?|lines?|items?|records?|entries|ops|allocs)(?:/op)?\b)`)
		phoneProseCue = regexp.MustCompile(`(?i)\b(?:phone|mobile|tel|cell)[ \t]+(?:no\.?|number)[ \t]*$`)
		phonePath = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9_.-]*)/$`)
		currencyCue = regexp.MustCompile(`(?i)(?:[$¥￥€£]|\b(?:usd|cny|rmb|eur|gbp))[ \t]*$`)
	})
}

type vendorRule struct {
	head         string
	suffix       *regexp.Regexp
	opaque, wide bool
}

func wordByte(c byte) bool   { return asciiAlnum(c) || c == '_' }
func asciiAlnum(c byte) bool { return c >= '0' && c <= '9' || c|32 >= 'a' && c|32 <= 'z' }
func tokenByte(c byte) bool  { return wordByte(c) || c == '-' }

// A lower-case slug such as a model name is not an opaque key. An undelimited
// value can use a single case, but must have both letters and digits.
func vendorOpaque(v string) bool {
	return strings.ContainsAny(v, "0123456789") && strings.Trim(v, "0123456789") != "" && !slugRE.MatchString(v)
}

func (m *masker) findVendorKeys(s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 128 || len(vendorHeads[c]) == 0 || i > 0 && tokenByte(s[i-1]) {
			continue
		}
		for _, r := range vendorHeads[c] {
			if !strings.HasPrefix(s[i:], r.head) {
				continue
			}
			a := i + len(r.head)
			b := a
			for b < len(s) && (tokenByte(s[b]) || r.wide && strings.ContainsRune("+/=", rune(s[b])) || r.head == "SG." && b == a+22 && s[b] == '.') {
				b++
			}
			if v := s[a:b]; r.suffix.MatchString(v) && (!r.opaque || vendorOpaque(v)) {
				m.learn(s[i:b], "API_KEY")
				i = b - 1
				break
			}
		}
	}
}

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
const base58Class = `[1-9A-HJ-NP-Za-km-z]`
const telegramShape = `[0-9]{8,12}:AA[A-Za-z0-9_-]{33}`

// A bare host is also common in tool output. Do not match a host embedded
// in another host or in an unrelated URL's path.
const hookURLStart = `(?:^|[\s"'(<\[=])(?:https?://)?`

func tokenEnd(s string, _, b int) bool   { return b == len(s) || !tokenByte(s[b]) }
func tokenEdges(s string, a, b int) bool { return (a == 0 || !tokenByte(s[a-1])) && tokenEnd(s, a, b) }

func zhipuValid(v string) bool {
	tail := v[33:]
	return vendorOpaque(tail) && tail != strings.ToLower(tail) && tail != strings.ToUpper(tail)
}

func decodeBase58(v string) []byte {
	var n, digit big.Int
	radix := big.NewInt(58)
	for i := range len(v) { // callers only pass matches of base58Class
		n.Mul(&n, radix)
		n.Add(&n, digit.SetInt64(int64(strings.IndexByte(base58Alphabet, v[i]))))
	}
	return append(make([]byte, len(v)-len(strings.TrimLeft(v, "1"))), n.Bytes()...)
}

func bitcoinPrivate(v string) bool {
	b := decodeBase58(v)
	if len(b) != 37 && len(b) != 38 && len(b) != 82 {
		return false
	}
	p, sum := b[:len(b)-4], b[len(b)-4:]
	h := sha256.Sum256(p)
	h = sha256.Sum256(h[:])
	if !bytes.Equal(h[:4], sum) {
		return false
	}
	if len(p) == 78 {
		return p[45] == 0 // BIP-32's private key marker, never an extended public key
	}
	return (p[0] == 0x80 || p[0] == 0xef) && (len(p) == 33 || p[33] == 1)
}

func seedAndPublic(b []byte) bool {
	return len(b) == ed25519.PrivateKeySize && bytes.Equal(ed25519.NewKeyFromSeed(b[:ed25519.SeedSize]), b)
}

func solanaArray(v string) bool {
	var b []byte
	return json.Unmarshal([]byte(v), &b) == nil && seedAndPublic(b)
}

func stellarSeed(v string) bool {
	b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(v)
	if err != nil || len(b) != 35 || b[0] != 18<<3 {
		return false
	}
	var crc uint16
	for _, c := range b[:33] {
		crc ^= uint16(c) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return b[33] == byte(crc) && b[34] == byte(crc>>8)
}

func cnIDValid(v string) bool {
	if _, err := time.Parse("20060102", v[6:14]); err != nil {
		return false
	}
	var sum int
	for i, w := range [...]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2} {
		sum += int(v[i]-'0') * w
	}
	return v[17]|32 == "10x98765432"[sum%11]|32
}

func (m *masker) findIBANs(s string, ids [][]int) {
	for _, pos := range ibanHead.FindAllStringIndex(s, -1) {
		a, b := pos[0], pos[1]
		head := strings.ToUpper(s[a:b])
		if n := ibanLengths[head[:2]]; n > 0 {
			if end := ibanEnd(s, b, n, head); end > b && !partialID(ids, a, end) {
				m.learn(s[a:end], "IBAN")
			}
		}
	}
}

func ibanEnd(s string, b, n int, head string) int {
	if head[2:] < "02" || head[2:] > "98" {
		return 0
	}
	rem := 0
	step := func(c byte) {
		if c >= '0' && c <= '9' {
			rem = (rem*10 + int(c-'0')) % 97
		} else {
			rem = (rem*100 + int((c|32)-'a') + 10) % 97
		}
	}
	grouped := b < len(s) && s[b] == ' '
	for i := 4; i < n; i++ {
		if grouped && i%4 == 0 && b < len(s) && s[b] == ' ' {
			b++
		}
		if b == len(s) || !asciiAlnum(s[b]) {
			return 0
		}
		step(s[b])
		b++
	}
	for i := range len(head) {
		step(head[i])
	}
	if rem != 1 || b < len(s) && wordByte(s[b]) {
		return 0
	}
	return b
}

func partialID(ids [][]int, a, b int) bool {
	i, _ := slices.BinarySearchFunc(ids, a, func(id []int, start int) int { return id[1] - 1 - start })
	for ; i < len(ids) && ids[i][0] < b; i++ {
		if a > ids[i][0] || b < ids[i][1] {
			return true
		}
	}
	return false
}

func isMetadataLabel(label string) bool {
	return metadataLabel.MatchString(camelBoundary.ReplaceAllString(strings.TrimRight(label, `"':= `+"\t\r\n"), `${1}_${2}`))
}

func phoneFieldName(field string) bool {
	name := camelBoundary.ReplaceAllString(field, `${1}_${2}`)
	return !nameLabelRE.MatchString(name) && phoneNameRE.MatchString(name)
}

func barePhoneAt(s string, a, b int) bool {
	if (a > 0 && wordByte(s[a-1])) || (b < len(s) && wordByte(s[b])) || !notInNumber(s, a, b) || phoneCount.MatchString(s[b:]) {
		return false
	}
	before := s[max(0, a-96):a]
	if g := phoneField.FindStringSubmatch(before); g != nil {
		return phoneFieldName(g[1]) || phoneProseCue.MatchString(strings.TrimRight(before, " \t\r\n:=：\"'"))
	}
	if seg := phonePath.FindStringSubmatch(before); seg != nil {
		return phoneNameRE.MatchString(seg[1])
	}
	return !currencyCue.MatchString(before) && (!phoneIDCue.MatchString(before) || phoneProseCue.MatchString(before))
}
