// Package match scores how well a creator fits a brand's brief.
//
// It is pure code with no database access, so the rules can be tested and
// changed in one place.
package match

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// Points available for each factor. They add up to 100.
const (
	MaxAudience    = 35.0
	MaxViews       = 25.0
	MaxTopic       = 20.0
	MaxEngagement  = 10.0
	MaxReliability = 10.0
)

// Score cut-offs. These are starting guesses: lower OpenScore if briefs get
// too few requests, raise it if brands decline most of them.
const (
	OpenScore = 60.0
	NearScore = 40.0

	// mustFloor is the share of a must-have target a creator has to reach.
	mustFloor = 0.5
	// budgetStretch is how far over budget a creator's usual price may be.
	budgetStretch = 1.2
	// goodEngagement is the interaction rate (%) that earns full marks.
	goodEngagement = 4.0
)

// Access levels.
const (
	Open   = "open"   // may send a request
	Near   = "near"   // may save the brief and see what is missing
	Hidden = "hidden" // left out of the feed, still found in search
)

// Must-have keys a brief can set.
var MustKeys = []string{"audience", "views", "niche", "language", "budget"}

// Audience holds shares in percent. City keys are lower case, country keys are
// two-letter codes, age keys look like "18-24", gender keys are "female"/"male".
type Audience struct {
	Cities    map[string]float64 `json:"cities"`
	Countries map[string]float64 `json:"countries"`
	Ages      map[string]float64 `json:"ages"`
	Genders   map[string]float64 `json:"genders"`
}

type Creator struct {
	Niches        []string
	Languages     []string
	PriceINR      int
	MedianViews   int
	EngagementPct float64
	Audience      Audience
	DealsDone     int
	DealsDropped  int
	AvgRating     float64
}

type Brief struct {
	Region       string
	MinLocalPct  float64
	Gender       string
	MinGenderPct float64
	Age          string
	MinAgePct    float64
	MinViews     int
	Niches       []string
	Languages    []string
	BudgetINR    int
	Must         []string
}

type Factor struct {
	Label  string  `json:"label"`
	Points float64 `json:"points"`
	Max    float64 `json:"max"`
	Note   string  `json:"note"`
}

// Segment is one factor's place on a 100-wide match strip.
type Segment struct {
	Factor
	X, Width, Fill float64
}

// Segments lays the factors side by side, each as wide as the points it is
// worth, so the strip shows both the score and where points were lost.
func (r Result) Segments() []Segment {
	const gap = 0.7
	var out []Segment
	x := 0.0
	for _, f := range r.Factors {
		w := f.Max - gap
		out = append(out, Segment{Factor: f, X: x, Width: w, Fill: math.Round(w*f.Points/f.Max*100) / 100})
		x += f.Max
	}
	return out
}

type Result struct {
	Score      float64  `json:"score"`
	Access     string   `json:"access"`
	Factors    []Factor `json:"factors"`
	Blocks     []string `json:"blocks"`
	LocalPct   float64  `json:"local_pct"`
	LocalViews int      `json:"local_views"`
}

// Rounded is the score shown to people.
func (r Result) Rounded() int { return int(math.Round(r.Score)) }

// Score compares a creator with a brief.
func Score(c Creator, b Brief) Result {
	var res Result
	must := func(k string) bool { return slices.Contains(b.Must, k) }

	// Audience: location counts double when gender or age is also set.
	type target struct {
		weight, have, want float64
		what               string
	}
	var targets []target
	localPct := c.Audience.RegionPct(b.Region)
	if b.Region != "" && b.MinLocalPct > 0 {
		targets = append(targets, target{2, localPct, b.MinLocalPct, "in " + RegionName(b.Region)})
	}
	if b.Gender != "" && b.MinGenderPct > 0 {
		targets = append(targets, target{1, c.Audience.Genders[b.Gender], b.MinGenderPct, b.Gender})
	}
	if b.Age != "" && b.MinAgePct > 0 {
		targets = append(targets, target{1, c.Audience.Ages[b.Age], b.MinAgePct, "aged " + b.Age})
	}
	audience, notes := 1.0, []string{}
	if len(targets) > 0 {
		var sum, weights float64
		for _, t := range targets {
			r := ratio(t.have, t.want)
			sum += r * t.weight
			weights += t.weight
			notes = append(notes, fmt.Sprintf("%.0f%% %s, brief asks %.0f%%", t.have, t.what, t.want))
			if must("audience") && r < mustFloor {
				res.Blocks = append(res.Blocks, fmt.Sprintf("This brand wants %.0f%% of the audience %s. Yours is %.0f%%.", t.want, t.what, t.have))
			}
		}
		audience = sum / weights
	} else {
		notes = append(notes, "No audience target set")
	}
	res.add("Audience", audience, MaxAudience, strings.Join(notes, "; "))

	views, note := 1.0, "No views target set"
	if b.MinViews > 0 {
		views = ratio(float64(c.MedianViews), float64(b.MinViews))
		note = fmt.Sprintf("%s typical views, brief asks %s", Short(c.MedianViews), Short(b.MinViews))
		if must("views") && views < mustFloor {
			res.Blocks = append(res.Blocks, fmt.Sprintf("This brand wants %s typical views. Yours is %s.", Short(b.MinViews), Short(c.MedianViews)))
		}
	}
	res.add("Views", views, MaxViews, note)

	niche, language := overlap(c.Niches, b.Niches), overlap(c.Languages, b.Languages)
	topicNote := "Topic and language fit"
	switch {
	case niche == 0 && language == 0:
		topicNote = "Different topic and language"
	case niche == 0:
		topicNote = "Different topic, language fits"
	case language == 0:
		topicNote = "Topic fits, different language"
	}
	if must("niche") && niche == 0 {
		res.Blocks = append(res.Blocks, "This brand only wants creators who cover "+strings.Join(b.Niches, ", ")+".")
	}
	if must("language") && language == 0 {
		res.Blocks = append(res.Blocks, "This brand only wants content in "+strings.Join(b.Languages, ", ")+".")
	}
	res.add("Topic and language", 0.6*niche+0.4*language, MaxTopic, topicNote)

	res.add("Engagement", ratio(c.EngagementPct, goodEngagement), MaxEngagement,
		fmt.Sprintf("%.1f%% of viewers interact", c.EngagementPct))

	// New creators get half marks so they are neither punished nor favoured.
	reliability, relNote := 0.5, "New here, no finished deals yet"
	if n := c.DealsDone + c.DealsDropped; n > 0 {
		completion := float64(c.DealsDone) / float64(n)
		rating := 0.5
		if c.AvgRating > 0 {
			rating = c.AvgRating / 5
		}
		reliability = 0.6*rating + 0.4*completion
		relNote = fmt.Sprintf("%d of %d deals finished", c.DealsDone, n)
		if c.AvgRating > 0 {
			relNote += fmt.Sprintf(", rated %.1f of 5", c.AvgRating)
		}
	}
	res.add("Reliability", reliability, MaxReliability, relNote)

	if must("budget") && b.BudgetINR > 0 && float64(c.PriceINR) > float64(b.BudgetINR)*budgetStretch {
		res.Blocks = append(res.Blocks, fmt.Sprintf("The budget is ₹%d and your usual price is ₹%d.", b.BudgetINR, c.PriceINR))
	}

	res.LocalPct = localPct
	res.LocalViews = int(math.Round(float64(c.MedianViews) * localPct / 100))
	// The rule uses the rounded score, because that is the one people see.
	switch shown := float64(res.Rounded()); {
	case shown >= OpenScore && len(res.Blocks) == 0:
		res.Access = Open
	case shown >= NearScore:
		res.Access = Near
	default:
		res.Access = Hidden
	}
	return res
}

func (r *Result) add(label string, share, max float64, note string) {
	points := share * max
	r.Score += points
	r.Factors = append(r.Factors, Factor{Label: label, Points: points, Max: max, Note: note})
}

func ratio(have, want float64) float64 {
	if want <= 0 {
		return 1
	}
	return math.Max(0, math.Min(1, have/want))
}

// overlap is 1 when the brief asks for nothing or any item is shared.
func overlap(have, want []string) float64 {
	if len(want) == 0 {
		return 1
	}
	for _, w := range want {
		if slices.Contains(have, w) {
			return 1
		}
	}
	return 0
}

// Short writes a count the way people say it: 950, 15K, 1.2 lakh.
func Short(n int) string {
	trim := func(f float64) string {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", f), ".0")
	}
	switch {
	case n >= 10_000_000:
		return trim(float64(n)/10_000_000) + " crore"
	case n >= 100_000:
		return trim(float64(n)/100_000) + " lakh"
	case n >= 1000:
		return trim(float64(n)/1000) + "K"
	}
	return fmt.Sprint(n)
}

// Median returns the middle value, which one viral post cannot distort.
func Median(v []int) int {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return s[mid]
	}
	return (s[mid-1] + s[mid]) / 2
}
