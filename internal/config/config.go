// Package config loads runtime configuration from a YAML file with ${ENV}
// expansion. A .env file in the working directory is loaded first so secrets
// live outside the YAML.
package config

import (
	"fmt"
	"os"

	"github.com/joho/godotenv"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Database DatabaseConfig `yaml:"database"`
	Crypto   CryptoConfig   `yaml:"crypto"`
	Chains   []ChainConfig  `yaml:"chains"`
}

type ServerConfig struct {
	APIAddr string `yaml:"api_addr"`
}

type DatabaseConfig struct {
	DSN      string `yaml:"dsn"`
	LogLevel string `yaml:"log_level"`
}

type CryptoConfig struct {
	KEKHex string `yaml:"kek_hex"`
}

// ChainConfig describes one blockchain endpoint. Kind selects the Chain adapter
// implementation ("evm" or "solana").
type ChainConfig struct {
	Name           string `yaml:"name"`
	Kind           string `yaml:"kind"`
	ChainID        int64  `yaml:"chain_id"`   // EVM only
	Commitment     string `yaml:"commitment"` // Solana only: "finalized" (default) / "confirmed"
	RPC            string `yaml:"rpc"`
	Explorer       string `yaml:"explorer"` // block explorer base URL, e.g. https://sepolia.etherscan.io
	Confirmations  uint64 `yaml:"confirmations"`
	StartBlock     uint64 `yaml:"start_block"`
	PollIntervalMs int    `yaml:"poll_interval_ms"`
	BlockBatch     uint64 `yaml:"block_batch"`
	ReorgDepth     uint64 `yaml:"reorg_depth"` // blocks to roll back / re-verify on a detected reorg
}

// Load reads .env (if present), then the YAML config at path (falling back to
// config.example.yaml), expanding ${ENV} references against the environment.
func Load(path string) (*Config, error) {
	_ = godotenv.Load() // best-effort; env may already be populated

	if _, err := os.Stat(path); os.IsNotExist(err) && path == "config.yaml" {
		path = "config.example.yaml"
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	expanded := os.ExpandEnv(string(raw))

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Server.APIAddr == "" {
		cfg.Server.APIAddr = ":8080"
	}
	for i := range cfg.Chains {
		if cfg.Chains[i].BlockBatch == 0 {
			cfg.Chains[i].BlockBatch = 5
		}
		if cfg.Chains[i].PollIntervalMs == 0 {
			cfg.Chains[i].PollIntervalMs = 4000
		}
		if cfg.Chains[i].ReorgDepth == 0 {
			cfg.Chains[i].ReorgDepth = 6
		}
	}
	return &cfg, nil
}

// Chain returns the config for a named chain.
func (c *Config) Chain(name string) (ChainConfig, bool) {
	for _, ch := range c.Chains {
		if ch.Name == name {
			return ch, true
		}
	}
	return ChainConfig{}, false
}
