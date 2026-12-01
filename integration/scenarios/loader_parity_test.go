package scenarios

import (
	"testing"

	"shingo/shared/loadervectors"
	"shingocore/dispatch"
)

// TestSizingVectorsStillDescribeCore checks the checked-in loader sizing
// vectors (shared/loadervectors) against Core's dispatch.BinsToReachThreshold,
// the one implementation left: the Edge's sizing went when Core came to count
// and place every carrier a loader asks for. The delivery-target vectors are
// TestDeliveryTargets_GoldenVectors's, in shingo-core/store/loaders. It reads
// Core alone, and carries no build tag, so it runs without docker.
func TestSizingVectorsStillDescribeCore(t *testing.T) {
	t.Parallel()
	v := loadervectors.MustLoad()
	for _, c := range v.Sizing {
		coreBins, coreOutcome, _ := dispatch.BinsToReachThreshold(c.Threshold, c.CurrentUOP, c.PerBinCapacity)
		if coreBins != c.WantBins || string(coreOutcome) != c.WantOutcome {
			t.Errorf("vector %q: core gives %d/%s, vector says %d/%s", c.Name, coreBins, coreOutcome, c.WantBins, c.WantOutcome)
		}
	}
}
