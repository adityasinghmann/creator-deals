package match

import (
	"math"
	"testing"
)

func cafe() Brief {
	return Brief{
		Region: "delhi-ncr", MinLocalPct: 50, MinViews: 20000,
		Niches: []string{"Food"}, Languages: []string{"Hindi"}, BudgetINR: 8000,
		Must: []string{"audience"},
	}
}

func foodie() Creator {
	return Creator{
		Niches: []string{"Food"}, Languages: []string{"Hindi", "English"},
		PriceINR: 7000, MedianViews: 15000, EngagementPct: 2.8,
		Audience: Audience{Cities: map[string]float64{"delhi": 25, "gurugram": 10, "noida": 5, "mumbai": 9}},
	}
}

// The worked example from the plan: 28 + 18.75 + 20 + 7 + 5.
func TestWorkedExample(t *testing.T) {
	r := Score(foodie(), cafe())
	if math.Abs(r.Score-78.75) > 0.001 {
		t.Fatalf("score = %v, want 78.75", r.Score)
	}
	if r.Access != Open || r.Rounded() != 79 {
		t.Fatalf("access = %s, rounded = %d", r.Access, r.Rounded())
	}
	if r.LocalViews != 6000 {
		t.Fatalf("local views = %d, want 6000", r.LocalViews)
	}
}

func TestPointsAddUpTo100(t *testing.T) {
	if sum := MaxAudience + MaxViews + MaxTopic + MaxEngagement + MaxReliability; sum != 100 {
		t.Fatalf("points add up to %v", sum)
	}
}

// Huge views must not buy a way past a must-have.
func TestMustHaveFloor(t *testing.T) {
	c := foodie()
	c.MedianViews = 5_000_000
	c.EngagementPct = 9
	c.Audience.Cities = map[string]float64{"delhi": 24}
	r := Score(c, cafe())
	if r.Score < OpenScore {
		t.Fatalf("score %v should be above the cut-off for this test", r.Score)
	}
	if r.Access != Near || len(r.Blocks) != 1 {
		t.Fatalf("access = %s, blocks = %v", r.Access, r.Blocks)
	}
	b := cafe()
	b.Must = nil
	if r := Score(c, b); r.Access != Open {
		t.Fatalf("without the must-have access = %s", r.Access)
	}
	c.Audience.Cities["delhi"] = 25 // exactly half of the target
	if r := Score(c, cafe()); r.Access != Open {
		t.Fatalf("half of a must-have should pass, got %s %v", r.Access, r.Blocks)
	}
}

func TestOtherMustHaves(t *testing.T) {
	for key, change := range map[string]func(*Creator){
		"views":    func(c *Creator) { c.MedianViews = 9999 },
		"niche":    func(c *Creator) { c.Niches = []string{"Tech"} },
		"language": func(c *Creator) { c.Languages = []string{"Tamil"} },
		"budget":   func(c *Creator) { c.PriceINR = 9601 },
	} {
		c, b := foodie(), cafe()
		b.Must = []string{key}
		if r := Score(c, b); len(r.Blocks) != 0 {
			t.Errorf("%s: unexpected blocks %v", key, r.Blocks)
		}
		change(&c)
		if r := Score(c, b); len(r.Blocks) != 1 || r.Access == Open {
			t.Errorf("%s: access %s, blocks %v", key, r.Access, r.Blocks)
		}
	}
}

func TestPoorFitIsHidden(t *testing.T) {
	c := Creator{Niches: []string{"Tech"}, Languages: []string{"Tamil"}, MedianViews: 500}
	if r := Score(c, cafe()); r.Access != Hidden {
		t.Fatalf("access = %s, score = %v", r.Access, r.Score)
	}
}

func TestReliability(t *testing.T) {
	base := Score(foodie(), cafe()).Score
	good, bad := foodie(), foodie()
	good.DealsDone, good.AvgRating = 4, 5
	bad.DealsDropped = 3
	if g := Score(good, cafe()).Score; g != base+5 {
		t.Errorf("perfect record adds 5 points, got %v over %v", g, base)
	}
	if s := Score(bad, cafe()).Score; s >= base {
		t.Errorf("dropping deals should cost points, got %v over %v", s, base)
	}
}

func TestMedianAndShort(t *testing.T) {
	if m := Median([]int{100, 900000, 120, 110}); m != 115 {
		t.Errorf("median = %d", m)
	}
	if Median(nil) != 0 {
		t.Error("empty median")
	}
	for n, want := range map[int]string{950: "950", 15000: "15K", 1500: "1.5K", 120000: "1.2 lakh", 20000000: "2 crore"} {
		if got := Short(n); got != want {
			t.Errorf("Short(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestRegions(t *testing.T) {
	a := Audience{Countries: map[string]float64{"IN": 88}, Cities: map[string]float64{"bangalore": 12}}
	if a.RegionPct("india") != 88 || a.RegionPct("bengaluru") != 12 || a.RegionPct("nowhere") != 0 {
		t.Error("region share is wrong")
	}
	if CityKey(" Delhi, Delhi") != "delhi" {
		t.Error("city key is wrong")
	}
}
