package vm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lima-vm/lima/v2/pkg/limatype"
)

func TestNetworkConfined(t *testing.T) {
	yes := true
	for name, tc := range map[string]struct {
		vmType   limatype.VMType
		networks []limatype.Network
		open     bool
	}{
		"none":         {limatype.QEMU, nil, false},
		"vz":           {limatype.VZ, nil, false},
		"shared":       {limatype.QEMU, []limatype.Network{{Lima: "user-v2"}}, true},
		"socket":       {limatype.QEMU, []limatype.Network{{Socket: "/tmp/vmnet.sock"}}, true},
		"vzNAT":        {limatype.VZ, []limatype.Network{{VZNAT: &yes}}, true},
		"interface":    {limatype.QEMU, []limatype.Network{{Interface: "lima0"}}, true},
		"second entry": {limatype.QEMU, []limatype.Network{{Lima: "a"}, {Lima: "b"}}, true},
		// No netstack of agent-vm's: their own network.
		"wsl2":     {limatype.WSL2, nil, true},
		"hcs":      {limatype.HCS, nil, true},
		"external": {"krunkit", nil, true},
		"unknown":  {"", nil, true},
	} {
		cfg := &limatype.LimaYAML{Networks: tc.networks}
		if tc.vmType != "" {
			cfg.VMType = &tc.vmType
		}
		err := NetworkConfined(cfg)
		if tc.open != errors.Is(err, ErrNetworkOpen) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Start refuses a VM whose config has a network, before booting anything.
func TestLimaStartRefusesNetworks(t *testing.T) {
	ctx := context.Background()
	l := newTestLima(t)
	none := []Mount{}
	if err := l.Create(ctx, "n-12345678", "template:debian-13", Settings{Mounts: &none}, io.Discard); err != nil {
		t.Fatal(err)
	}
	yamlPath := filepath.Join(os.Getenv("LIMA_HOME"), "n-12345678", "lima.yaml")
	orig, _ := os.ReadFile(yamlPath)
	if err := os.WriteFile(yamlPath, append(orig, "\nnetworks:\n- lima: user-v2\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Start(ctx, "n-12345678", io.Discard); !errors.Is(err, ErrNetworkOpen) {
		t.Fatalf("start: %v", err)
	}
}
