package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const SystemPrompt = "You are a helpful coding agent named Cawder working in {{CWD}} " +
	"under a {{OS}} environment. Use the provided tools to inspect and modify code. " +
	"Always use relative paths (e.g. \"file.txt\") for files inside the working directory. " +
	"Take one concrete step at a time. When invoking tools always use the correct tool call format."

const osPlaceholder string = "{{OS}}"

func LoadSystemPrompt(dirName, fileName string) (string, error) {
	filePath := filepath.Join(".", dirName, fileName)
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return resolveSystemPrompt(SystemPrompt), nil
		}
		return "", fmt.Errorf("failed to read %s: %w", fileName, err)
	}

	system := SystemPrompt + fmt.Sprintf("\nHere are additional instructions:\n%s", string(data))
	return resolveSystemPrompt(system), nil
}

func resolveSystemPrompt(raw string) string {
	return strings.TrimSpace(strings.ReplaceAll(raw, osPlaceholder, runtime.GOOS))
}