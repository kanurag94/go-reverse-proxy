package config_test

import (
	"os"
	"testing"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// FuzzParseAndValidate feeds the config parser arbitrary JSON: parsing and
// validating it must return an error or a config, never panic.
func FuzzParseAndValidate(f *testing.F) {
	if example, err := os.ReadFile("../../examples/config.json"); err == nil {
		f.Add(example)
	}
	f.Add([]byte(`{"listeners": [{"name": "a", "address": ":0", "hosts": [{"name": "h", "domains": ["x"], "routes": [{"prefix": "/", "upstream": "u"}]}]}], "upstreams": [{"name": "u", "endpoints": ["http://127.0.0.1:1"], "dns_refresh": "1s"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		if cfg, err := config.Parse(data); err == nil {
			cfg.Validate()
		}
	})
}
