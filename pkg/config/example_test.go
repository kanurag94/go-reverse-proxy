package config_test

import (
	"fmt"

	"github.com/kanurag94/go-reverse-proxy/pkg/config"
)

// Parse reads a config without checking it; Validate reports its first problem.
func ExampleParse() {
	cfg, err := config.Parse([]byte(`{
	  "listeners": [{"name": "public", "address": ":8080",
	    "hosts": [{"name": "site", "domains": ["example.com"],
	      "routes": [{"prefix": "/", "upstream": "web"}]}]}],
	  "upstreams": [{"name": "web", "endpoints": ["http://127.0.0.1:9000"],
	    "cache": {"enabled": true}}]
	}`))
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(cfg.Validate(), cfg.Upstreams[0].CacheEnabled())
	// Output: <nil> true
}
