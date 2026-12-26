package main

import (
	"testing"
	"time"
)

func TestImportOptionsForLocalStateWiresPluginAuthParserFactory(t *testing.T) {
	opts := importOptionsForLocalState("/tmp/config.yaml", "/tmp/auths", nil, 30*time.Second)
	if opts.PluginAuthParserFactory == nil {
		t.Fatal("importOptionsForLocalState().PluginAuthParserFactory = nil, want non-nil")
	}
	if opts.ConfigPath != "/tmp/config.yaml" || opts.AuthDir != "/tmp/auths" || opts.NodeHeartbeatTimeout != 30*time.Second {
		t.Fatalf("unexpected import options: %+v", opts)
	}
}
