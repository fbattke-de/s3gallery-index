// Package places maps coordinates to the nearest town, fully offline.
// Data: GeoNames (https://www.geonames.org), CC BY 4.0.
package places

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"math"
	"strconv"
	"strings"
	"sync"
)

//go:embed cities.tsv.gz
var raw []byte

type city struct {
	lat, lon float64
	name     string
}

const maxDistanceKm = 40

var (
	once sync.Once
	grid map[[2]int][]city
)

func load() {
	grid = map[[2]int][]city{}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) != 5 {
			continue
		}
		lat, _ := strconv.ParseFloat(f[0], 64)
		lon, _ := strconv.ParseFloat(f[1], 64)
		parts := []string{f[2]}
		if f[3] != "" && f[3] != f[2] {
			parts = append(parts, f[3])
		}
		parts = append(parts, f[4])
		k := cell(lat, lon)
		grid[k] = append(grid[k], city{lat, lon, strings.Join(parts, ", ")})
	}
}

func cell(lat, lon float64) [2]int {
	return [2]int{int(math.Floor(lat)), int(math.Floor(lon))}
}

// Lookup returns "Town, Region, CC", or "" when no town is nearby.
func Lookup(lat, lon float64) string {
	once.Do(load)
	c := cell(lat, lon)
	cosLat := math.Cos(lat * math.Pi / 180)
	span := 1
	if cosLat < 0.4 {
		span = 3
	}
	best, name := math.Inf(1), ""
	for dy := -1; dy <= 1; dy++ {
		for dx := -span; dx <= span; dx++ {
			x := c[1] + dx
			if x < -180 {
				x += 360
			} else if x >= 180 {
				x -= 360
			}
			for _, t := range grid[[2]int{c[0] + dy, x}] {
				dLon := math.Mod(t.lon-lon+540, 360) - 180
				a, b := (t.lat-lat)*111.2, dLon*111.2*cosLat
				if d := a*a + b*b; d < best {
					best, name = d, t.name
				}
			}
		}
	}
	if best > maxDistanceKm*maxDistanceKm {
		return ""
	}
	return name
}
