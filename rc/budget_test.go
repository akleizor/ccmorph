package rc

import (
	"testing"
	"time"
)

func TestProxyStopGraceFitsHostGrace(t *testing.T) {
	if proxyStopGrace+time.Second > hostGrace {
		t.Fatalf("proxy stop grace %v leaves less than 1s to reap before supervisor SIGKILL at %v", proxyStopGrace, hostGrace)
	}
}
