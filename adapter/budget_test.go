package adapter

import (
	"testing"
	"time"

	"github.com/akleizor/ccmorph/translator"
	"github.com/akleizor/ccmorph/util/bridge"
)

func TestTranslatorShutdownFitsBridgeTermGrace(t *testing.T) {
	const innerBudget = translator.ServerShutdownTimeout + translator.BridgeStopGrace
	if innerBudget+time.Second > bridge.TermGrace {
		t.Fatalf("translator shutdown budget %v leaves less than 1s before bridge SIGKILL at %v", innerBudget, bridge.TermGrace)
	}
}
