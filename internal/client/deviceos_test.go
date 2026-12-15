package client

import (
	"runtime"
	"testing"
)

func TestDeviceOS(t *testing.T) {
	for in, want := range map[string]string{"": runtime.GOOS, "fnos": "fnos", "haiku": runtime.GOOS} {
		t.Setenv("MESHNET_OS", in)
		if got := deviceOS(); got != want {
			t.Errorf("MESHNET_OS=%q: 上报 %q，应为 %q", in, got, want)
		}
	}
}
