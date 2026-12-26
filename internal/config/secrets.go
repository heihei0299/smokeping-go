package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

func expandPlain(s string) (string, error) {
	var firstErr error
	out := hiddenPattern.ReplaceAllStringFunc(s, func(match string) string {
		if firstErr != nil {
			return match
		}
		name := hiddenPattern.FindStringSubmatch(match)[1]
		v, ok := os.LookupEnv(name)
		if !ok {
			firstErr = fmt.Errorf("environment variable %s is not set", name)
			return ""
		}
		return v
	})
	if firstErr != nil {
		return "", firstErr
	}
	if strings.Contains(out, "${") {
		return "", errors.New("malformed environment reference")
	}
	return out, nil
}

func resolveSecret(field, s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "@file:") {
		name := strings.TrimPrefix(s, "@file:")
		if name == "" || strings.ContainsRune(name, '\x00') {
			return "", fmt.Errorf("%s: invalid secret file path", field)
		}
		info, err := os.Stat(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
		if !info.Mode().IsRegular() || info.Size() > 64<<10 {
			return "", fmt.Errorf("%s: secret file must be a regular file under 64 KiB", field)
		}
		b, err := os.ReadFile(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("%s: secret file is empty", field)
		}
		return v, nil
	}
	return expandPlain(s)
}
