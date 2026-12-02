package geoip

import (
	_ "embed"
	"encoding/json"
	"math"
)

// country-points.json is a derivative of mledoze/countries countries.json,
// git blob e95ddc067e6cac2210c6e301397b5a5843e53657 (2026-12-02).
// Source: https://github.com/mledoze/countries
// Only cca2 and latlng are retained. Data is ODbL-1.0; see country-points.LICENSE.
// These are country representatives, not the location of an individual address.
//
//go:embed country-points.json
var countryPointData []byte

var countryPoints = func() map[string][2]float64 {
	var points map[string][2]float64
	if err := json.Unmarshal(countryPointData, &points); err != nil {
		panic(err) // Invalid embedded source data is a build defect.
	}
	return points
}()

// DistanceKM returns the great-circle distance between country representatives.
// Unknown countries have no fabricated coordinate or distance.
func DistanceKM(origin, destination string) (float64, bool) {
	a, knownA := countryPoints[origin]
	b, knownB := countryPoints[destination]
	if !knownA || !knownB {
		return 0, false
	}
	latA, latB := a[0]*math.Pi/180, b[0]*math.Pi/180
	dLat, dLon := latB-latA, (b[1]-a[1])*math.Pi/180
	h := math.Pow(math.Sin(dLat/2), 2) + math.Cos(latA)*math.Cos(latB)*math.Pow(math.Sin(dLon/2), 2)
	// IUGG mean Earth radius, in kilometres; this converts units, not a cutoff.
	return 6371.0088 * 2 * math.Asin(math.Sqrt(min(1, max(0, h)))), true
}
