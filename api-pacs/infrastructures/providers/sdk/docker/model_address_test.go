package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"testing"
)

func TestModelAddressAcceptsExactNameOrVerifiedShortID(t *testing.T) {
	const (
		containerID   = "63086c8a92f904326a3fa82e7756158d929e5c5f7fe23c596453a46e85d5d406"
		containerName = "medgemma"
	)
	want := netip.MustParseAddrPort("172.18.0.52:80")

	for _, reference := range []string{containerName, containerID[:12]} {
		t.Run(reference, func(t *testing.T) {
			sdk := modelAddressTestSDK(t, containerID, containerName)
			got, err := sdk.ModelAddress(context.Background(), reference)
			if err != nil {
				t.Fatalf("resolve %q: %v", reference, err)
			}
			if got != want {
				t.Fatalf("resolve %q: got %s, want %s", reference, got, want)
			}
		})
	}
}

func TestModelAddressRejectsShortIDThatDoesNotMatchInspectedContainer(t *testing.T) {
	sdk := modelAddressTestSDK(
		t,
		"aaaaaaaaaaaa0000000000000000000000000000000000000000000000000000",
		"medgemma",
	)
	if _, err := sdk.ModelAddress(context.Background(), "bbbbbbbbbbbb"); err == nil {
		t.Fatal("accepted a short ID that does not match the inspected container")
	}
}

func modelAddressTestSDK(t *testing.T, containerID, containerName string) *DockerSDK {
	t.Helper()
	sdk := renameTestSDK(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"Id":   containerID,
			"Name": "/" + containerName,
			"NetworkSettings": map[string]interface{}{
				"Networks": map[string]interface{}{
					"pacs-net": map[string]string{"IPAddress": "172.18.0.52"},
				},
			},
		})
	})
	sdk.Network = "pacs-net"
	return sdk
}
