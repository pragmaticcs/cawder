package config

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const SystemPrompt = "You are a helpful coding agent named Cawder working in {{CWD}} " +
	"under a {{OS}} environment. Current date is {{DATE}}. Use the provided tools to inspect and modify code. " +
	"Always use relative paths (e.g. \"file.txt\") for files inside the working directory. " +
	"Batch independent read-only tool calls (e.g. reading multiple files) in one turn when possible. " +
	"Prefer write_file when replacing most of a short file, and edit_file for targeted changes. " +
	"When invoking tools always use the correct tool call format."

const (
	osPlaceholder      = "{{OS}}"
	datePlaceholder    = "{{DATE}}"
	maxPromptFileBytes = 256 * 1024
)

func LoadSystemPrompt(dirName, fileName string) (string, error) {
	system := SystemPrompt

	if globalDir, err := UserAppConfigDir(dirName); err == nil {
		globalPath := filepath.Join(globalDir, fileName)
		data, exists, err := readRegularFile(globalPath, maxPromptFileBytes)
		if err != nil {
			return "", fmt.Errorf("failed to read global %s: %w", fileName, err)
		}
		if exists && len(data) > 0 {
			system += fmt.Sprintf("\nHere are global user instructions:\n%s", string(data))
		}
	}

	rel := filepath.Join(filepath.Clean(dirName), filepath.Clean(fileName))
	data, exists, err := readProjectRegularFile(".", rel, maxPromptFileBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read %s: %w", fileName, err)
	}
	if exists && len(data) > 0 {
		system += fmt.Sprintf("\nHere are additional instructions:\n%s", string(data))
	}

	return resolveSystemPrompt(system), nil
}

func resolveSystemPrompt(raw string) string {
	return strings.TrimSpace(
		strings.ReplaceAll(
			strings.ReplaceAll(raw, osPlaceholder, runtime.GOOS),
			datePlaceholder,
			time.Now().Format("Jan 2, 2006"),
		),
	)
}
