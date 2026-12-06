package debugger

import (
	"path"
	"strings"
)

// NormalizeBaseDir normalizes a BASEDIR path to forward slashes with a single
// trailing slash (or empty string if dir is empty).
func NormalizeBaseDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	dir = strings.ReplaceAll(dir, "\\", "/")
	dir = path.Clean(dir)
	if dir == "." {
		return ""
	}
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	return dir
}

func cleanPrefix(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.Trim(p, "/")
	if p == "" || p == "." {
		return ""
	}
	return path.Clean(p)
}

// NormalizePath normalizes a Lua chunk source name or breakpoint filename using
// MobDebug v0.805 rules: strip leading '@', convert backslashes to '/', prefix
// a leading "../" with baseDir (so it can resolve to an absolute path), clean
// '.' and '..' segments, strip leading "./", and strip baseDir prefix.
//
// It returns both the display path (preserving original casing) and the match
// key (lowercased when caseInsensitive is true).
func NormalizePath(raw, baseDir string, caseInsensitive bool) (display, key string) {
	if raw == "" {
		return "", ""
	}
	// Preserve special Lua source markers ("=...", "[Go]", "[C]") verbatim.
	if raw[0] == '=' || (raw[0] == '[' && raw[len(raw)-1] == ']') {
		if caseInsensitive {
			return raw, strings.ToLower(raw)
		}
		return raw, raw
	}

	p := strings.TrimPrefix(raw, "@")
	p = strings.ReplaceAll(p, "\\", "/")
	// MobDebug: `if find(file, "^%.%./") then file = basedir..file end`.
	if baseDir != "" && strings.HasPrefix(p, "../") {
		p = baseDir + p
	}
	// Handle MobDebug's collapse of "/./" and leading "./" via path.Clean.
	if p != "" {
		cleaned := path.Clean(p)
		if cleaned == "." {
			p = ""
		} else {
			p = strings.TrimPrefix(cleaned, "./")
		}
	}

	if baseDir != "" {
		if caseInsensitive {
			lp := strings.ToLower(p)
			lb := strings.ToLower(baseDir)
			if strings.HasPrefix(lp, lb) {
				p = p[len(baseDir):]
			}
		} else if strings.HasPrefix(p, baseDir) {
			p = p[len(baseDir):]
		}
	}

	p = strings.TrimPrefix(p, "./")
	if caseInsensitive {
		return p, strings.ToLower(p)
	}
	return p, p
}

// applySourcePrefix prepends prefix + "/" to display/key unless already prefixed.
func applySourcePrefix(display, key, prefix string, caseInsensitive bool) (string, string) {
	if prefix == "" || display == "" || display[0] == '=' || display[0] == '[' {
		return display, key
	}
	prefSlash := prefix + "/"
	if caseInsensitive {
		lp := strings.ToLower(prefSlash)
		if !strings.HasPrefix(key, lp) {
			display = prefSlash + display
			key = lp + key
		}
		return display, key
	}
	if !strings.HasPrefix(display, prefSlash) {
		display = prefSlash + display
		key = prefSlash + key
	}
	return display, key
}

type cachedPath struct {
	gen     uint64
	display string
	key     string
}
