package main

import (
	"errors"
	"math"
)

const earthRadiusMeters = 6371000.0

// GeofenceConfig menyimpan titik koordinat kantor dan batas radius absen.
type GeofenceConfig struct {
	Enabled      bool
	OfficeLat    float64
	OfficeLng    float64
	RadiusMeters float64
}

// ValidateCoords memastikan nilai latitude dan longitude valid secara geografis.
func ValidateCoords(lat, lng float64) error {
	if math.IsNaN(lat) || math.IsNaN(lng) || lat < -90 || lat > 90 || lng < -180 || lng > 180 {
		return errors.New("GPS coordinates out of valid range")
	}
	return nil
}

// HaversineDistanceMeters menghitung jarak permukaan bumi (meter) antara 2 koordinat GPS.
func HaversineDistanceMeters(lat1, lng1, lat2, lng2 float64) float64 {
	toRad := func(deg float64) float64 { return deg * math.Pi / 180.0 }

	dLat := toRad(lat2 - lat1)
	dLng := toRad(lng2 - lng1)

	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(lat1))*math.Cos(toRad(lat2))*
			math.Sin(dLng/2)*math.Sin(dLng/2)

	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
	return earthRadiusMeters * c
}

// Validate mengembalikan jarak (meter) dan apakah posisi berada di dalam radius kantor.
func (g GeofenceConfig) Validate(lat, lng float64) (distance float64, inside bool) {
	distance = HaversineDistanceMeters(g.OfficeLat, g.OfficeLng, lat, lng)
	rounded := math.Round(distance*100) / 100
	return rounded, distance <= g.RadiusMeters
}
