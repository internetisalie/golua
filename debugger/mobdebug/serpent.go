package mobdebug

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/internetisalie/golua/debugger"
	rt "github.com/internetisalie/golua/runtime"
)

var reNumFormat = regexp.MustCompile(`^%[+\-0 #]*([0-9]{1,2})?(\.[0-9]{1,2})?[eEfFgGaA]$`)

func sanitizeNumFormat(f string) string {
	if reNumFormat.MatchString(f) {
		return f
	}
	return "%.17g"
}

// SerpentOptions mirrors Paul Kulchenko's Serpent v0.302 options used by
// MobDebug v0.805 (dump and line).
type SerpentOptions struct {
	Name       string // Local variable name for Dump ("_"); empty for Line
	Compact    bool   // Omit spaces around '=', ',', ';'
	Sparse     bool   // Emit explicit [i]= keys for sparse arrays
	NoCode     bool   // Replace functions with "function() --[[..skipped..]] end"
	NoHuge     bool   // Do not emit 1/0 --[[math.huge]] for infinities
	SortKeys   bool   // Sort non-array table keys alphanumerically
	Comment    int    // 0 = none, >0 = max depth for comments, <0 = unlimited
	MaxLevel   int    // 0 = unlimited; >0 = max table nesting depth
	MaxNum     int    // 0 = unlimited; >0 = max elements per table
	MaxLength  int    // 0 = unlimited; >0 = max serialized chars per table
	NumFormat  string // Float printf format; default "%.17g"
	StackLevel int    // Optional `stack` param parsed from EXEC `-- {...}`
}

// DefaultDumpOptions returns Serpent.dump's default options:
// {name = "_", compact = true, sparse = true}.
func DefaultDumpOptions() SerpentOptions {
	return SerpentOptions{
		Name:      "_",
		Compact:   true,
		Sparse:    true,
		NumFormat: "%.17g",
	}
}

// DefaultLineOptions returns Serpent.line's default options:
// {sortkeys = true, comment = true}.
func DefaultLineOptions() SerpentOptions {
	return SerpentOptions{
		SortKeys:  true,
		Comment:   -1, // unlimited
		NumFormat: "%.17g",
	}
}

// Dump serializes v using Serpent's dump format (`do local _=...;return _;end`).
func Dump(v rt.Value, opts SerpentOptions) string {
	if opts.Name == "" {
		opts.Name = "_"
	}
	opts.NumFormat = sanitizeNumFormat(opts.NumFormat)
	return serialize(v, opts)
}

// Line serializes v using Serpent's single-line format.
func Line(v rt.Value, opts SerpentOptions) string {
	opts.Name = ""
	opts.NumFormat = sanitizeNumFormat(opts.NumFormat)
	return serialize(v, opts)
}

var luaKeywords = map[string]bool{
	"and": true, "break": true, "do": true, "else": true, "elseif": true,
	"end": true, "false": true, "for": true, "function": true, "global": true,
	"goto": true, "if": true, "in": true, "local": true, "nil": true,
	"not": true, "or": true, "repeat": true, "return": true, "then": true,
	"true": true, "until": true, "while": true,
}

func isPlainIdent(s string) bool {
	if s == "" || luaKeywords[s] {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isAlpha {
				return false
			}
		} else if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func refIdentity(v rt.Value) (any, bool) {
	switch v.Type() {
	case rt.TableType:
		return v.AsTable(), true
	case rt.FunctionType:
		return v.AsCallable(), true
	case rt.ThreadType:
		return v.AsThread(), true
	case rt.UserDataType:
		return v.AsUserData(), true
	default:
		return nil, false
	}
}

type serializer struct {
	opts      SerpentOptions
	space     string
	iname     string
	numFormat string
	maxLevel  int
	remLen    int
	hasMaxLen bool
	seen      map[any]string
	sref      []string
	syms      map[string]int
	symn      int
}

func serialize(v rt.Value, opts SerpentOptions) string {
	space := " "
	if opts.Compact {
		space = ""
	}
	iname := "_" + opts.Name
	maxLevel := opts.MaxLevel
	if maxLevel <= 0 {
		maxLevel = math.MaxInt
	}
	numFmt := sanitizeNumFormat(opts.NumFormat)
	st := &serializer{
		opts:      opts,
		space:     space,
		iname:     iname,
		numFormat: numFmt,
		maxLevel:  maxLevel,
		remLen:    opts.MaxLength,
		hasMaxLen: opts.MaxLength > 0,
		seen:      make(map[any]string),
		sref:      []string{"local " + iname + "={}"},
		syms:      make(map[string]int),
	}

	sepr := ";" + space
	var nameKey rt.Value
	if opts.Name != "" {
		nameKey = rt.StringValue(opts.Name)
	}
	body := st.val2str(v, nameKey, "", "", false, 0)
	tail := ""
	if len(st.sref) > 1 {
		tail = strings.Join(st.sref, sepr) + sepr
	}
	if opts.Name == "" {
		warn := ""
		if opts.Comment != 0 && len(st.sref) > 1 {
			warn = space + "--[[incomplete output with shared/self-references skipped]]"
		}
		return body + warn
	}
	return "do local " + body + sepr + tail + "return " + opts.Name + sepr + "end"
}

func (st *serializer) comment(text string, level int) string {
	if st.opts.Comment == 0 {
		return ""
	}
	if st.opts.Comment > 0 && level >= st.opts.Comment {
		return ""
	}
	return " --[[" + text + "]]"
}

func (st *serializer) safestr(v rt.Value) string {
	switch v.Type() {
	case rt.NilType:
		return "nil"
	case rt.BoolType:
		if v.AsBool() {
			return "true"
		}
		return "false"
	case rt.IntType:
		return strconv.FormatInt(v.AsInt(), 10)
	case rt.FloatType:
		f := v.AsFloat()
		if math.IsInf(f, 1) {
			if st.opts.NoHuge {
				return "math.huge"
			}
			return "1/0 --[[math.huge]]"
		}
		if math.IsInf(f, -1) {
			if st.opts.NoHuge {
				return "-math.huge"
			}
			return "-1/0 --[[-math.huge]]"
		}
		if math.IsNaN(f) {
			return "0/0"
		}
		return fmt.Sprintf(st.numFormat, f)
	case rt.StringType:
		return quoteLuaString(v.AsString())
	default:
		return debugger.SafeValueDisplay(v)
	}
}

// quoteLuaString formats s identically to Lua 5.2+'s ("%q"):format(s):gsub("\010","n"):gsub("\026","\\026").
func quoteLuaString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\n':
			b.WriteString(`\n`)
		default:
			if c < 0x20 || c == 0x7f {
				if i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
					fmt.Fprintf(&b, `\%03d`, c)
				} else {
					fmt.Fprintf(&b, `\%d`, c)
				}
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (st *serializer) safename(path string, key rt.Value) (spath, sname string) {
	if key.IsNil() {
		return path, ""
	}
	if s, ok := key.TryString(); ok && isPlainIdent(s) {
		if path != "" {
			return path + "." + s, s
		}
		return s, s
	}
	safe := "[" + st.safestr(key) + "]"
	return path + safe, safe
}

func (st *serializer) gensym(v rt.Value) string {
	raw := debugger.SafeValueDisplay(v)
	var clean strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			clean.WriteByte(c)
		}
	}
	s := clean.String()
	// Replace first digit-starting alphanumeric run with a sequential symbol number (matching Serpent).
	var out strings.Builder
	out.WriteByte('_')
	for i := 0; i < len(s); {
		if s[i] >= '0' && s[i] <= '9' && i+1 < len(s) {
			j := i + 1
			for j < len(s) {
				j++
			}
			run := s[i:j]
			id, ok := st.syms[run]
			if !ok {
				st.symn++
				id = st.symn
				st.syms[run] = id
			}
			out.WriteString(strconv.Itoa(id))
			i = j
		} else {
			out.WriteByte(s[i])
			i++
		}
	}
	return out.String()
}

func (st *serializer) val2str(v rt.Value, key rt.Value, insref, path string, plainindex bool, level int) string {
	spath, sname := st.safename(path, key)
	var tag string
	if plainindex {
		if key.Type() == rt.IntType || key.Type() == rt.FloatType {
			tag = ""
		} else if s, ok := key.TryString(); ok {
			tag = s + st.space + "=" + st.space
		}
	} else if !key.IsNil() {
		tag = sname + st.space + "=" + st.space
	}

	if id, isRef := refIdentity(v); isRef {
		if prev, exists := st.seen[id]; exists {
			st.sref = append(st.sref, spath+st.space+"="+st.space+prev)
			return tag + "nil" + st.comment("ref", level)
		}
	}

	switch v.Type() {
	case rt.TableType:
		tbl := v.AsTable()
		if level >= st.maxLevel {
			return tag + "{}" + st.comment("maxlvl", level)
		}
		ref := spath
		if insref != "" {
			ref = insref
		}
		st.seen[tbl] = ref

		if firstKey, _, ok := tbl.Next(rt.NilValue); !ok || firstKey.IsNil() {
			return tag + "{}" + st.comment(debugger.SafeValueDisplay(v), level)
		}
		if st.hasMaxLen && st.remLen < 0 {
			return tag + "{}" + st.comment("maxlen", level)
		}

		// Determine array length matching Lua #t (preserving holes like {nil, "file.lua", ...}).
		arrLen := int(tbl.Len())
		maxn := arrLen
		if st.opts.MaxNum > 0 && maxn > st.opts.MaxNum {
			maxn = st.opts.MaxNum
		}

		keys := make([]rt.Value, 0, maxn)
		arrayKeySet := make(map[int64]bool, maxn)
		for i := 1; i <= maxn; i++ {
			keys = append(keys, rt.IntValue(int64(i)))
			arrayKeySet[int64(i)] = true
		}

		if st.opts.MaxNum == 0 || len(keys) < st.opts.MaxNum {
			k := rt.NilValue
			for {
				if !st.opts.SortKeys && st.opts.MaxNum > 0 && len(keys) >= st.opts.MaxNum {
					break
				}
				nk, _, ok := tbl.Next(k)
				if !ok || nk.IsNil() {
					break
				}
				k = nk
				if ki, isInt := nk.TryInt(); isInt && ki >= 1 && ki <= int64(maxn) && arrayKeySet[ki] {
					continue
				}
				keys = append(keys, nk)
			}
		}

		if st.opts.SortKeys && len(keys) > maxn {
			sortSerpentKeys(keys, arrayKeySet)
		}
		if st.opts.MaxNum > 0 && len(keys) > st.opts.MaxNum {
			keys = keys[:st.opts.MaxNum]
		}

		effSparse := st.opts.Sparse && len(keys) > maxn

		out := make([]string, 0, len(keys))
		for idx, k := range keys {
			val := tbl.Get(k)
			pidx := (idx+1) <= maxn && !effSparse
			if effSparse && val.IsNil() {
				continue
			}
			kt := k.Type()
			if kt == rt.TableType || kt == rt.FunctionType || kt == rt.ThreadType || kt == rt.UserDataType {
				kid, _ := refIdentity(k)
				if _, seenK := st.seen[kid]; !seenK {
					st.sref = append(st.sref, "")
					pos := len(st.sref) - 1
					sym := st.gensym(k)
					kpath, _ := st.safename(st.iname, rt.StringValue(sym))
					st.sref[pos] = st.val2str(k, rt.StringValue(kpath), kpath, st.iname, true, level+1)
					if st.seen[kid] == "" {
						st.seen[kid] = kpath
					}
				}
				st.sref = append(st.sref, "")
				pos := len(st.sref) - 1
				kref := st.seen[kid]
				if kref == "" {
					kref = st.gensym(k)
				}
				entryPath := ref + "[" + kref + "]"
				var vstr string
				if vid, isVRef := refIdentity(val); isVRef && st.seen[vid] != "" {
					vstr = st.seen[vid]
				} else {
					vstr = st.val2str(val, rt.NilValue, entryPath, "", false, level+1)
				}
				st.sref[pos] = entryPath + st.space + "=" + st.space + vstr
				if st.hasMaxLen {
					st.remLen -= len(st.sref[pos])
					if st.remLen < 0 {
						break
					}
				}
			} else {
				elem := st.val2str(val, k, "", ref, pidx, level+1)
				out = append(out, elem)
				if st.hasMaxLen {
					st.remLen -= len(elem)
					if st.remLen < 0 {
						break
					}
				}
			}
		}

		body := strings.Join(out, ","+st.space)
		return tag + "{" + body + "}" + st.comment(debugger.SafeValueDisplay(v), level)

	case rt.FunctionType:
		fn := v.AsCallable()
		ref := spath
		if insref != "" {
			ref = insref
		}
		st.seen[fn] = ref
		if st.opts.NoCode {
			return tag + "function() --[[..skipped..]] end" + st.comment(debugger.SafeValueDisplay(v), level)
		}
		return tag + quoteLuaString(debugger.SafeValueDisplay(v))

	case rt.ThreadType, rt.UserDataType:
		id, _ := refIdentity(v)
		ref := spath
		if insref != "" {
			ref = insref
		}
		st.seen[id] = ref
		return tag + quoteLuaString(debugger.SafeValueDisplay(v))

	default:
		return tag + st.safestr(v)
	}
}

func sortSerpentKeys(keys []rt.Value, arrayKeySet map[int64]bool) {
	sortKey := func(v rt.Value) string {
		prefix := "z"
		switch v.Type() {
		case rt.IntType:
			if arrayKeySet[v.AsInt()] {
				prefix = "0"
			} else {
				prefix = "a"
			}
		case rt.FloatType:
			prefix = "a"
		case rt.StringType:
			prefix = "b"
		}
		return prefix + padDigits(debugger.SafeValueDisplay(v), 12)
	}
	sort.Slice(keys, func(i, j int) bool {
		return sortKey(keys[i]) < sortKey(keys[j])
	})
}

func padDigits(s string, width int) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] >= '0' && s[i] <= '9' {
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			digits := s[i:j]
			if len(digits) < width {
				for pad := width - len(digits); pad > 0; pad-- {
					b.WriteByte('0')
				}
			}
			b.WriteString(digits)
			i = j
		} else {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// ParseParams extracts and parses optional MobDebug `-- { key = val, ... }`
// trailing parameters from a STACK or EXEC command line.
// It returns the parsed options applied over base and a map of explicitly set keys.
func ParseParams(line string, base SerpentOptions) (SerpentOptions, map[string]bool) {
	set := make(map[string]bool)
	body, ok := extractTrailingParams(line)
	if !ok {
		return base, set
	}
	// Strip outer '{' and '}'.
	inner := strings.TrimSpace(body[1 : len(body)-1])
	if inner == "" {
		return base, set
	}
	pairs := splitTopLevel(inner, ',')
	for _, pair := range pairs {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		eq := strings.IndexByte(pair, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(pair[:eq])
		v := strings.TrimSpace(pair[eq+1:])
		set[k] = true
		switch k {
		case "maxlevel":
			if n, err := strconv.Atoi(v); err == nil {
				base.MaxLevel = n
			} else {
				// Like MobDebug's tonumber(params.maxlevel) check: a
				// non-numeric maxlevel is ignored entirely.
				delete(set, k)
			}
		case "maxnum":
			if n, err := strconv.Atoi(v); err == nil {
				base.MaxNum = n
			}
		case "maxlength":
			if n, err := strconv.Atoi(v); err == nil {
				base.MaxLength = n
			}
		case "stack":
			if n, err := strconv.Atoi(v); err == nil {
				base.StackLevel = n
			}
		case "nocode":
			if b, ok := parseLuaBool(v); ok {
				base.NoCode = b
			}
		case "sparse":
			if b, ok := parseLuaBool(v); ok {
				base.Sparse = b
			}
		case "compact":
			if b, ok := parseLuaBool(v); ok {
				base.Compact = b
			}
		case "sortkeys":
			if b, ok := parseLuaBool(v); ok {
				base.SortKeys = b
			}
		case "nohuge":
			if b, ok := parseLuaBool(v); ok {
				base.NoHuge = b
			}
		case "comment":
			if b, ok := parseLuaBool(v); ok {
				if b {
					base.Comment = -1
				} else {
					base.Comment = 0
				}
			} else if n, err := strconv.Atoi(v); err == nil {
				base.Comment = n
			}
		case "numformat":
			if unq, ok := unquoteLuaString(v); ok && reNumFormat.MatchString(unq) {
				base.NumFormat = unq
			}
		}
	}
	return base, set
}

// extractTrailingParams finds a trailing `-- { ... }` comment at the end of line
// matching MobDebug's `string.match(line, "--%s*(%b{})%s*$")`.
func extractTrailingParams(line string) (string, bool) {
	trimmed := strings.TrimRight(line, " \t\r\n")
	if !strings.HasSuffix(trimmed, "}") {
		return "", false
	}
	// Walk backwards from trailing '}' to find its matching '{' (ignoring strings).
	depth := 0
	inStr := byte(0)
	openIdx := -1
	for i := len(trimmed) - 1; i >= 0; i-- {
		c := trimmed[i]
		if inStr != 0 {
			if c == inStr {
				bs := 0
				for j := i - 1; j >= 0 && trimmed[j] == '\\'; j-- {
					bs++
				}
				if bs%2 == 0 {
					inStr = 0
				}
			}
			continue
		}
		if c == '"' || c == '\'' {
			bs := 0
			for j := i - 1; j >= 0 && trimmed[j] == '\\'; j-- {
				bs++
			}
			if bs%2 == 0 {
				inStr = c
			}
			continue
		}
		if c == '}' {
			depth++
		} else if c == '{' {
			depth--
			if depth == 0 {
				openIdx = i
				break
			}
		}
	}
	if openIdx < 2 {
		return "", false
	}
	before := strings.TrimRight(trimmed[:openIdx], " \t")
	if !strings.HasSuffix(before, "--") {
		return "", false
	}
	return trimmed[openIdx:], true
}

func splitTopLevel(s string, sep byte) []string {
	var parts []string
	depth := 0
	inStr := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == inStr {
				inStr = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			inStr = c
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			depth--
		default:
			if c == sep && depth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func parseLuaBool(s string) (bool, bool) {
	switch s {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func unquoteLuaString(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}
	q := s[0]
	if (q != '"' && q != '\'') || s[len(s)-1] != q {
		return "", false
	}
	return s[1 : len(s)-1], true
}
