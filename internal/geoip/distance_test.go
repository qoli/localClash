package geoip

import (
	"math"
	"testing"
)

func TestCountryRepresentativeDistance(t *testing.T) {
	if distance, known := DistanceKM("CN", "CN"); !known || distance != 0 {
		t.Fatal("same-country distance")
	}
	near, known := DistanceKM("CN", "JP")
	if !known {
		t.Fatal("missing representative")
	}
	far, _ := DistanceKM("CN", "US")
	if near <= 0 || far <= near {
		t.Fatal("great-circle ranking")
	}
	reverse, _ := DistanceKM("JP", "CN")
	if math.Abs(reverse-near) > 1e-6 {
		t.Fatal("asymmetric distance")
	}
	if _, known := DistanceKM("", "JP"); known {
		t.Fatal("unknown origin fabricated a distance")
	}
	if _, known := DistanceKM("CN", "ZZ"); known {
		t.Fatal("unknown egress fabricated a distance")
	}
}
