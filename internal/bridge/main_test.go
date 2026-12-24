package bridge

import (
	"os"
	"testing"

	"github.com/atompi/mt/internal/testutil"
)

func TestMain(m *testing.M) {
	if testutil.IsHelper() {
		if err := testutil.RunHelper(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
