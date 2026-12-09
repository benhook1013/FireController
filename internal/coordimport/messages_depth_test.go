package coordimport

import (
	"errors"
	"testing"

	"github.com/benhook1013/FireController/internal/core"
)

func TestNewPreparedMessageSourceDepthKeepsSelectableBoundary(t *testing.T) {
	for _, depth := range []int{1, maxPreparedSourceMappings - 1, maxPreparedSourceMappings} {
		if err := validateNewSourceDepth(depth); err != nil {
			t.Fatalf("selectable depth %d rejected: %v", depth, err)
		}
	}
	var failure *core.Error
	if err := validateNewSourceDepth(maxPreparedSourceMappings + 1); !errors.As(err, &failure) || failure.Code != "prepared_import_work_limit" {
		t.Fatalf("depth beyond selection boundary: %v", err)
	}
}
