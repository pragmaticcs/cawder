package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
)

type (
	AgentConfig struct {
		Selected string                `toml:"selected"`
		Models   map[string]AgentModel `toml:"models"`
		System   string                `toml:"-"`
	}
	AgentModel struct {
		Name    string                    `toml:"name"`
		Url     string                    `toml:"url"`
		Key     string                    `toml:"key,omitempty"`
		Context int                       `toml:"context"`
		Params  *AgentModelSamplingParams `toml:"params,omitempty"`
	}
	AgentModelSamplingParams struct {
		Temperature       *float64       `toml:"temperature,omitempty"`
		TopP              *float64       `toml:"top_p,omitempty"`
		TopK              *int           `toml:"top_k,omitempty"`
		MinP              *float64       `toml:"min_p,omitempty"`
		RepetitionPenalty *float64       `toml:"repetition_penalty,omitempty"`
		PresencePenalty   *float64       `toml:"presence_penalty,omitempty"`
		FrequencyPenalty  *float64       `toml:"frequency_penalty,omitempty"`
		Extra             map[string]any `toml:"extra,omitempty"`
	}
)

func DefaultAgentConfig() AgentConfig {
	return AgentConfig{
		Selected: "local",
		Models: map[string]AgentModel{
			"local": {
				Name:    "MODEL_NAME",
				Url:     "http://127.0.0.1:8080/v1",
				Key:     "API_KEY",
				Context: 65536,
				Params: &AgentModelSamplingParams{
					Temperature:       new(0.6),
					TopP:              new(0.95),
					TopK:              new(20),
					MinP:              new(0.0),
					RepetitionPenalty: new(1.0),
					PresencePenalty:   new(0.0),
					FrequencyPenalty:  new(0.0),
				},
			},
		},
	}
}

func LoadConfig(dirName, fileName string) (*AgentConfig, error) {
	dirPath := filepath.Join(".", dirName)
	filePath := filepath.Join(dirPath, fileName)

	if _, err := os.Stat(filePath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(dirPath, 0755); err != nil {
				return nil, fmt.Errorf("failed to create config directory: %w", err)
			}

			cfg := DefaultAgentConfig()

			data, err := toml.Marshal(cfg)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal default config: %w", err)
			}

			if err := os.WriteFile(filePath, data, 0644); err != nil {
				return nil, fmt.Errorf("failed to write default config file: %w", err)
			}

			return &cfg, nil
		}

		return nil, fmt.Errorf("error accessing config file: %w", err)
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg AgentConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	return &cfg, nil
}
