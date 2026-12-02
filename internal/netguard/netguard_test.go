package netguard

import (
	"context"
	"testing"
)

func TestCheckHost(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "10.1.2.3", "169.254.169.254", "[::1]", "0.0.0.0", "100.64.1.1",
		"fd00::1", "localhost", "api.localhost",
	} {
		if err := CheckHost(context.Background(), host); err == nil {
			t.Errorf("%s: expected block", host)
		}
	}
	for _, host := range []string{"93.184.215.14", "2606:4700::1"} {
		if err := CheckHost(context.Background(), host); err != nil {
			t.Errorf("%s: unexpected block: %v", host, err)
		}
	}
}
