package filetree

import (
	"errors"
	"path"
	"strings"
)

const (
	LinksSkip     = "skip"
	LinksPreserve = "preserve"
)

func ValidateLinkStrategy(strategy string) error {
	if strategy == LinksSkip || strategy == LinksPreserve {
		return nil
	}
	return errors.New("links must be either skip or preserve")
}

func MatchExcluded(relative string, patterns []string) bool {
	relative = strings.TrimPrefix(strings.ReplaceAll(relative, "\\", "/"), "./")
	base := path.Base(relative)
	for _, pattern := range patterns {
		pattern = strings.TrimPrefix(strings.ReplaceAll(pattern, "\\", "/"), "./")
		if matched, err := path.Match(pattern, relative); err == nil && matched {
			return true
		}
		if !strings.Contains(pattern, "/") {
			if matched, err := path.Match(pattern, base); err == nil && matched {
				return true
			}
		}
	}
	return false
}

func ValidatePatterns(patterns []string) error {
	for _, pattern := range patterns {
		if pattern == "" {
			return errors.New("exclude pattern cannot be empty")
		}
		if _, err := path.Match(strings.ReplaceAll(pattern, "\\", "/"), ""); err != nil {
			return err
		}
	}
	return nil
}

func CleanRelative(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || strings.ContainsRune(name, 0) || path.IsAbs(name) {
		return "", errors.New("archive path must be relative")
	}
	cleaned := path.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("archive path escapes the transfer root")
	}
	first := cleaned
	if slash := strings.IndexByte(first, '/'); slash >= 0 {
		first = first[:slash]
	}
	if strings.Contains(first, ":") {
		return "", errors.New("archive path contains a volume prefix")
	}
	return cleaned, nil
}

func CleanSymlinkTarget(relative, target string) (string, error) {
	target = strings.ReplaceAll(target, "\\", "/")
	if target == "" || strings.ContainsRune(target, 0) || path.IsAbs(target) {
		return "", errors.New("symbolic link target must be relative")
	}
	first := target
	if slash := strings.IndexByte(first, '/'); slash >= 0 {
		first = first[:slash]
	}
	if strings.Contains(first, ":") {
		return "", errors.New("symbolic link target contains a volume prefix")
	}
	resolved := path.Clean(path.Join(path.Dir(relative), target))
	if _, err := CleanRelative(resolved); err != nil {
		return "", errors.New("symbolic link target escapes the transfer root")
	}
	return target, nil
}
