package projection

import (
	"fmt"
	"testing"

	"github.com/johan-st/phos/storage"
)

func TestOverviewFacetsAreBoundedAndAccountForOmittedValues(t *testing.T) {
	var counts FacetCounts
	for i := 0; i < 1100; i++ {
		counts.Add(fmt.Sprint(i))
	}
	counts.Add("0")
	counts.Add("")
	facet := counts.Result()
	total := facet.Other
	for _, v := range facet.Values {
		total += v.Count
	}
	if len(counts.counts) != 1000 || len(facet.Values) != 8 || total != 1102 || facet.Values[0] != (storage.FacetValue{Value: "0", Count: 2}) {
		t.Fatalf("facet bounds: %+v", facet)
	}
}
