package match

import (
	"math"
	"strings"
)

// Region groups the city names platforms report into the area a brand means.
// Add a line here to support a new area.
type Region struct {
	Key    string
	Name   string
	Cities []string
}

const AllIndia = "india"

var Regions = []Region{
	{AllIndia, "India", nil},
	{"delhi-ncr", "Delhi NCR", []string{"delhi", "new delhi", "gurugram", "gurgaon", "noida", "greater noida", "ghaziabad", "faridabad"}},
	{"mumbai", "Mumbai region", []string{"mumbai", "navi mumbai", "thane", "kalyan", "dombivli", "kalyan-dombivli", "mira-bhayandar", "vasai-virar", "panvel"}},
	{"bengaluru", "Bengaluru", []string{"bengaluru", "bangalore"}},
	{"hyderabad", "Hyderabad", []string{"hyderabad", "secunderabad"}},
	{"chennai", "Chennai", []string{"chennai"}},
	{"kolkata", "Kolkata", []string{"kolkata", "howrah"}},
	{"pune", "Pune", []string{"pune", "pimpri-chinchwad", "pimpri"}},
	{"ahmedabad", "Ahmedabad", []string{"ahmedabad", "gandhinagar"}},
	{"chandigarh", "Chandigarh tricity", []string{"chandigarh", "mohali", "panchkula", "sahibzada ajit singh nagar"}},
	{"jaipur", "Jaipur", []string{"jaipur"}},
	{"lucknow", "Lucknow", []string{"lucknow"}},
	{"indore", "Indore", []string{"indore"}},
	{"kochi", "Kochi", []string{"kochi", "cochin", "ernakulam"}},
	{"patna", "Patna", []string{"patna"}},
	{"ranchi", "Ranchi", []string{"ranchi"}},
	{"bhubaneswar", "Bhubaneswar", []string{"bhubaneswar", "cuttack"}},
	{"guwahati", "Guwahati", []string{"guwahati"}},
}

func FindRegion(key string) (Region, bool) {
	for _, r := range Regions {
		if r.Key == key {
			return r, true
		}
	}
	return Region{}, false
}

func RegionName(key string) string {
	if r, ok := FindRegion(key); ok {
		return r.Name
	}
	return key
}

// CityKey turns "Delhi, Delhi" or " Gurgaon " into the key used in Audience.
func CityKey(s string) string {
	s, _, _ = strings.Cut(s, ",")
	return strings.ToLower(strings.TrimSpace(s))
}

// RegionPct adds up the audience share across a region's cities.
func (a Audience) RegionPct(key string) float64 {
	if key == AllIndia {
		return a.Countries["IN"]
	}
	r, ok := FindRegion(key)
	if !ok {
		return 0
	}
	var sum float64
	for _, c := range r.Cities {
		sum += a.Cities[c]
	}
	return math.Min(sum, 100)
}
