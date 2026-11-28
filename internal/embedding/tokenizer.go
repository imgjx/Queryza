package embedding

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"unicode"
)

// Tokenizer 支持两种主流结构：
//   - BPE + ByteLevel（awaembedding / GPT-2 风格）
//   - WordPiece + BertNormalizer（BGE / M3E 等 BERT 系）
//
// 只实现编码（推理不需要解码），但覆盖 tokenizer.json 里的
// normalizer / pre_tokenizer / post_processor / added_tokens。
type Tokenizer struct {
	modelType string
	vocab     map[string]int
	rev       map[int]string
	merges    map[string]int
	added     []addedToken
	special   map[string]int

	lowercase     bool
	stripAccents  bool
	cleanText     bool
	handleChinese bool
	preType       string
	preRegex      bool
	byteMode      bool
	byteEnc       [256]rune

	unk      string
	prefix   string
	maxChars int

	post postProcessor
}

type addedToken struct {
	Content string
	ID      int
	Special bool
}

type postProcessor struct {
	Type   string `json:"type"`
	Single []struct {
		SpecialToken *struct {
			ID string `json:"id"`
		} `json:"SpecialToken"`
		Sequence *struct {
			ID string `json:"id"`
		} `json:"Sequence"`
	} `json:"single"`
}

type tokenizerJSON struct {
	AddedTokens []struct {
		ID      int    `json:"id"`
		Content string `json:"content"`
		Special bool   `json:"special"`
	} `json:"added_tokens"`
	Normalizer *struct {
		Type               string `json:"type"`
		CleanText          bool   `json:"clean_text"`
		HandleChineseChars bool   `json:"handle_chinese_chars"`
		Lowercase          bool   `json:"lowercase"`
		StripAccents       *bool  `json:"strip_accents"`
	} `json:"normalizer"`
	PreTokenizer *struct {
		Type           string `json:"type"`
		AddPrefixSpace bool   `json:"add_prefix_space"`
		UseRegex       bool   `json:"use_regex"`
	} `json:"pre_tokenizer"`
	PostProcessor *postProcessor `json:"post_processor"`
	Model         struct {
		Type                    string            `json:"type"`
		Vocab                   map[string]int    `json:"vocab"`
		Merges                  []json.RawMessage `json:"merges"`
		UnkToken                string            `json:"unk_token"`
		ContinuingSubwordPrefix string            `json:"continuing_subword_prefix"`
		MaxInputCharsPerWord    int               `json:"max_input_chars_per_word"`
	} `json:"model"`
}

// LoadTokenizer 读取 tokenizer.json。
func LoadTokenizer(path string) (*Tokenizer, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var tf tokenizerJSON
	if err := json.Unmarshal(b, &tf); err != nil {
		return nil, fmt.Errorf("解析 tokenizer.json: %w", err)
	}
	t := &Tokenizer{
		modelType: strings.ToLower(tf.Model.Type),
		vocab:     tf.Model.Vocab,
		rev:       make(map[int]string, len(tf.Model.Vocab)),
		merges:    make(map[string]int, len(tf.Model.Merges)),
		special:   map[string]int{},
		unk:       tf.Model.UnkToken,
		prefix:    tf.Model.ContinuingSubwordPrefix,
		maxChars:  tf.Model.MaxInputCharsPerWord,
	}
	if t.maxChars <= 0 {
		t.maxChars = 100
	}
	if t.prefix == "" {
		t.prefix = "##"
	}
	for k, v := range tf.Model.Vocab {
		t.rev[v] = k
	}
	if tf.Model.Type == "BPE" || tf.Model.Type == "ByteLevelBPE" {
		t.byteMode = true
		t.byteEnc = bytesToUnicode()
	}
	if tf.Normalizer != nil {
		t.lowercase = tf.Normalizer.Lowercase
		t.cleanText = tf.Normalizer.CleanText
		t.handleChinese = tf.Normalizer.HandleChineseChars
		if tf.Normalizer.StripAccents != nil {
			t.stripAccents = *tf.Normalizer.StripAccents
		}
	}
	if tf.PreTokenizer != nil {
		t.preType = tf.PreTokenizer.Type
		t.preRegex = tf.PreTokenizer.UseRegex
		if t.preType == "ByteLevel" {
			t.byteMode = true
			t.byteEnc = bytesToUnicode()
		}
	}
	if tf.PostProcessor != nil {
		t.post = *tf.PostProcessor
	}
	for _, a := range tf.AddedTokens {
		t.added = append(t.added, addedToken{Content: a.Content, ID: a.ID, Special: a.Special})
		if a.Special {
			t.special[a.Content] = a.ID
		}
		if _, ok := t.vocab[a.Content]; !ok {
			t.vocab[a.Content] = a.ID
			t.rev[a.ID] = a.Content
		}
	}
	sort.Slice(t.added, func(i, j int) bool { return len(t.added[i].Content) > len(t.added[j].Content) })
	// merges：既支持 ["a","b"] 也支持 "a b"
	for i, raw := range tf.Model.Merges {
		var pair []string
		if err := json.Unmarshal(raw, &pair); err == nil && len(pair) == 2 {
			t.merges[pair[0]+"\x00"+pair[1]] = i
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			if j := strings.IndexByte(s, ' '); j > 0 {
				t.merges[s[:j]+"\x00"+s[j+1:]] = i
			}
		}
	}
	return t, nil
}

func (t *Tokenizer) VocabSize() int { return len(t.vocab) }

// Encode 返回模型输入 id（含特殊 token，按 tokenizer.json 的模板）。
func (t *Tokenizer) Encode(text string) []int {
	text = strings.TrimSpace(text)
	if text == "" {
		return t.wrap(nil)
	}
	var ids []int
	// 先按 added tokens 切分（emoji、[MASK] 等）
	for len(text) > 0 {
		hit := -1
		for i := range t.added {
			if t.added[i].Content != "" && strings.HasPrefix(text, t.added[i].Content) {
				hit = i
				break
			}
		}
		if hit >= 0 {
			ids = append(ids, t.added[hit].ID)
			text = text[len(t.added[hit].Content):]
			continue
		}
		// 找到下一个 added token 的位置
		next := -1
		for i := range t.added {
			if t.added[i].Content == "" {
				continue
			}
			if p := strings.Index(text, t.added[i].Content); p > 0 && (next < 0 || p < next) {
				next = p
			}
		}
		chunk := text
		if next > 0 {
			chunk, text = text[:next], text[next:]
		} else {
			text = ""
		}
		ids = append(ids, t.encodeChunk(chunk)...)
	}
	return t.wrap(ids)
}

func (t *Tokenizer) wrap(ids []int) []int {
	if t.post.Type != "TemplateProcessing" || len(t.post.Single) == 0 {
		return ids
	}
	out := make([]int, 0, len(ids)+2)
	for _, el := range t.post.Single {
		if el.SpecialToken != nil {
			if id, ok := t.special[el.SpecialToken.ID]; ok {
				out = append(out, id)
			} else if id, ok := t.vocab[el.SpecialToken.ID]; ok {
				out = append(out, id)
			}
			continue
		}
		if el.Sequence != nil {
			out = append(out, ids...)
		}
	}
	return out
}

func (t *Tokenizer) encodeChunk(chunk string) []int {
	chunk = t.normalize(chunk)
	if strings.TrimSpace(chunk) == "" {
		return nil
	}
	var pieces []string
	if t.preType == "ByteLevel" || strings.EqualFold(t.preType, "bytelevel") {
		if t.preRegex {
			pieces = gpt2Split(chunk)
		} else {
			// use_regex=false：不做预切分，整段直接做字节级 BPE
			pieces = []string{chunk}
		}
	} else {
		pieces = bertSplit(chunk)
	}
	var out []int
	for _, p := range pieces {
		if p == "" {
			continue
		}
		if t.modelType == "wordpiece" {
			out = append(out, t.wordPiece(p)...)
			continue
		}
		// BPE
		s := p
		if t.byteMode {
			var b strings.Builder
			for i := 0; i < len(p); i++ {
				b.WriteRune(t.byteEnc[p[i]])
			}
			s = b.String()
		}
		out = append(out, t.bpe(s)...)
	}
	return out
}

func (t *Tokenizer) normalize(s string) string {
	if t.cleanText {
		var b strings.Builder
		for _, r := range s {
			if r == 0 || r == 0xFFFD {
				continue
			}
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteRune(' ')
				continue
			}
			if unicode.IsControl(r) {
				continue
			}
			if unicode.IsSpace(r) {
				b.WriteRune(' ')
				continue
			}
			b.WriteRune(r)
		}
		s = b.String()
	}
	if t.handleChinese {
		var b strings.Builder
		for _, r := range s {
			if isCJK(r) {
				b.WriteRune(' ')
				b.WriteRune(r)
				b.WriteRune(' ')
			} else {
				b.WriteRune(r)
			}
		}
		s = b.String()
	}
	if t.lowercase {
		s = strings.ToLower(s)
	}
	if t.stripAccents {
		s = stripAccents(s)
	}
	return s
}

func (t *Tokenizer) wordPiece(piece string) []int {
	runes := []rune(piece)
	if len(runes) > t.maxChars {
		return []int{t.unkID()}
	}
	var out []int
	start := 0
	for start < len(runes) {
		end := len(runes)
		cur := -1
		for start < end {
			sub := string(runes[start:end])
			if start > 0 {
				sub = t.prefix + sub
			}
			if id, ok := t.vocab[sub]; ok {
				cur = id
				break
			}
			end--
		}
		if cur < 0 {
			return []int{t.unkID()}
		}
		out = append(out, cur)
		start = end
	}
	return out
}

func (t *Tokenizer) unkID() int {
	if id, ok := t.vocab[t.unk]; ok {
		return id
	}
	return 100
}

// bpe 标准合并算法：每次合并 rank 最小的相邻符号对。
func (t *Tokenizer) bpe(s string) []int {
	sym := []string{}
	for _, r := range s {
		sym = append(sym, string(r))
	}
	if len(sym) == 0 {
		return nil
	}
	for {
		bestRank := 1 << 30
		best := -1
		for i := 0; i+1 < len(sym); i++ {
			if r, ok := t.merges[sym[i]+"\x00"+sym[i+1]]; ok && r < bestRank {
				bestRank, best = r, i
			}
		}
		if best < 0 {
			break
		}
		merged := sym[best] + sym[best+1]
		next := make([]string, 0, len(sym)-1)
		next = append(next, sym[:best]...)
		next = append(next, merged)
		next = append(next, sym[best+2:]...)
		sym = next
	}
	out := make([]int, 0, len(sym))
	for _, s := range sym {
		if id, ok := t.vocab[s]; ok {
			out = append(out, id)
		} else {
			out = append(out, t.unkID())
		}
	}
	return out
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0x2A700 && r <= 0x2B73F) ||
		(r >= 0x2B740 && r <= 0x2B81F) ||
		(r >= 0x2B820 && r <= 0x2CEAF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x2F800 && r <= 0x2FA1F)
}

// bertSplit 近似 BertPreTokenizer：空白与标点切分，CJK 单字成词。
func bertSplit(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			flush()
		case isCJK(r):
			flush()
			out = append(out, string(r))
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			flush()
			out = append(out, string(r))
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return out
}

// gpt2Split 复刻 GPT-2 的预切分规则（ByteLevel + use_regex=true 时使用）。
func gpt2Split(s string) []string {
	rs := []rune(s)
	var out []string
	i := 0
	for i < len(rs) {
		if unicode.IsSpace(rs[i]) {
			j := i
			for j < len(rs) && unicode.IsSpace(rs[j]) {
				j++
			}
			if j == len(rs) {
				out = append(out, string(rs[i:j]))
				break
			}
			if j-i > 1 {
				out = append(out, string(rs[i:j-1]))
			}
			i = j - 1 // 留一个空格并入后面的词
		}
		// 英文缩写：'s 't 're 've 'm 'll 'd
		if rs[i] == '\'' {
			matched := false
			for _, c := range []string{"s", "t", "re", "ve", "m", "ll", "d"} {
				cr := []rune(c)
				if i+1+len(cr) <= len(rs) && strings.EqualFold(string(rs[i+1:i+1+len(cr)]), c) {
					out = append(out, string(rs[i:i+1+len(cr)]))
					i += 1 + len(cr)
					matched = true
					break
				}
			}
			if matched {
				continue
			}
		}
		start := i
		kind := runeKind(rs[i])
		if kind == kindSpace {
			i++
			if i >= len(rs) {
				out = append(out, string(rs[start:i]))
				break
			}
			kind = runeKind(rs[i])
		}
		if kind == kindSpace {
			out = append(out, string(rs[start:i]))
			continue
		}
		i++
		for i < len(rs) && runeKind(rs[i]) == kind {
			i++
		}
		out = append(out, string(rs[start:i]))
	}
	return out
}

const (
	kindLetter = iota
	kindNumber
	kindOther
	kindSpace
)

func runeKind(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return kindSpace
	case unicode.IsLetter(r):
		return kindLetter
	case unicode.IsNumber(r):
		return kindNumber
	default:
		return kindOther
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// bytesToUnicode 是 GPT-2 的字节到可见字符映射。
func bytesToUnicode() [256]rune {
	var bs []int
	for b := 33; b <= 126; b++ {
		bs = append(bs, b)
	}
	for b := 161; b <= 172; b++ {
		bs = append(bs, b)
	}
	for b := 174; b <= 255; b++ {
		bs = append(bs, b)
	}
	cs := append([]int{}, bs...)
	n := 0
	for b := 0; b < 256; b++ {
		found := false
		for _, x := range bs {
			if x == b {
				found = true
				break
			}
		}
		if !found {
			bs = append(bs, b)
			cs = append(cs, 256+n)
			n++
		}
	}
	var out [256]rune
	for i := range bs {
		out[bs[i]] = rune(cs[i])
	}
	return out
}

// stripAccents 做基础的重音去除（Latin 范围），中文模型不依赖。
func stripAccents(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 0x00C0 && r <= 0x00FF && r != 0x00D7 && r != 0x00F7:
			if repl, ok := accentMap[r]; ok {
				b.WriteRune(repl)
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

var accentMap = map[rune]rune{
	'À': 'A', 'Á': 'A', 'Â': 'A', 'Ã': 'A', 'Ä': 'A', 'Å': 'A', 'Æ': 'A',
	'Ç': 'C', 'È': 'E', 'É': 'E', 'Ê': 'E', 'Ë': 'E', 'Ì': 'I', 'Í': 'I',
	'Î': 'I', 'Ï': 'I', 'Ð': 'D', 'Ñ': 'N', 'Ò': 'O', 'Ó': 'O', 'Ô': 'O',
	'Õ': 'O', 'Ö': 'O', 'Ø': 'O', 'Ù': 'U', 'Ú': 'U', 'Û': 'U', 'Ü': 'U',
	'Ý': 'Y', 'Þ': 'T', 'ß': 's', 'à': 'a', 'á': 'a', 'â': 'a', 'ã': 'a',
	'ä': 'a', 'å': 'a', 'æ': 'a', 'ç': 'c', 'è': 'e', 'é': 'e', 'ê': 'e',
	'ë': 'e', 'ì': 'i', 'í': 'i', 'î': 'i', 'ï': 'i', 'ð': 'd', 'ñ': 'n',
	'ò': 'o', 'ó': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o', 'ø': 'o', 'ù': 'u',
	'ú': 'u', 'û': 'u', 'ü': 'u', 'ý': 'y', 'þ': 't', 'ÿ': 'y',
}
