package reviewsize

import (
	"strings"
	"testing"
)

func TestIndependentLimitsAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name              string
		limits            Limits
		files             int64
		warning           bool
		remaining, excess int64
	}{
		{"disabled", Limits{}, 96, false, -1, -1},
		{"suggestion only", Limits{Suggested: 80}, 96, true, -1, -1},
		{"maximum only", Limits{Maximum: 100}, 96, false, 4, -1},
		{"combined", Limits{80, 100}, 96, true, 4, -1},
		{"at suggestion", Limits{80, 100}, 80, false, 20, -1},
		{"at maximum", Limits{80, 100}, 100, true, 0, -1},
		{"over maximum", Limits{80, 100}, 104, true, -1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			zero := int64(0)
			a := Assess(7, tc.limits, &tc.files, &zero, 0)
			if tc.limits == (Limits{}) {
				if a != nil {
					t.Fatal(a)
				}
				return
			}
			if a == nil || !Valid(*a, 7) || a.AboveSuggested != tc.warning {
				t.Fatal(a)
			}
			if tc.remaining < 0 {
				if a.RemainingFiles != nil {
					t.Fatal(a)
				}
			} else if a.RemainingFiles == nil || *a.RemainingFiles != tc.remaining {
				t.Fatal(a)
			}
			if tc.excess < 0 {
				if a.ExcessFiles != nil {
					t.Fatal(a)
				}
			} else if a.ExcessFiles == nil || *a.ExcessFiles != tc.excess {
				t.Fatal(a)
			}
			if tc.limits.Maximum == 0 && (strings.Contains(a.Message, "remaining") || strings.Contains(a.Message, "maximum review size")) {
				t.Fatal(a.Message)
			}
		})
	}
}

func TestUnknownCountsAndHistoricalContext(t *testing.T) {
	a := Assess(7, Limits{80, 100}, nil, nil, 0)
	if !Valid(*a, 7) || a.AboveSuggested || a.RemainingFiles != nil || strings.Contains(a.Message, "No completed reviews") {
		t.Fatal(a)
	}
	files, completed := int64(96), int64(6)
	a = Assess(7, Limits{80, 100}, &files, &completed, 8)
	if !Valid(*a, 7) || !strings.Contains(a.Message, "6 completed reviews (historical)") || strings.Contains(a.Message, "before starting review") {
		t.Fatal(a)
	}
	wrong := int64(5)
	a.RemainingFiles = &wrong
	if Valid(*a, 7) {
		t.Fatal("inconsistent headroom accepted")
	}
	if !Valid(*Unavailable(7), 7) {
		t.Fatal("unavailable information must remain representable")
	}
}

func TestAssessRejectsOutOfRangeLimits(t *testing.T) {
	const max = 100000
	count := int64(8)
	for _, limits := range []Limits{{Suggested: -1}, {Maximum: -1}, {Suggested: max + 1}, {Maximum: max + 1}, {Suggested: -1, Maximum: max}, {Suggested: max, Maximum: max + 1}} {
		if got := Assess(7, limits, &count, nil, 0); got != nil {
			t.Errorf("Assess accepted out-of-range limits %+v: %+v", limits, got)
		}
	}
	for _, limits := range []Limits{{Suggested: max}, {Maximum: max}, {Suggested: max, Maximum: max}} {
		got := Assess(7, limits, &count, nil, 0)
		if got == nil || !Valid(*got, 7) {
			t.Errorf("Assess rejected boundary limits %+v: %+v", limits, got)
		}
	}
}

func TestValidRejectsInvalidAssessments(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	valid := *Assess(7, Limits{80, 100}, n(96), n(1), 2)
	for _, tc := range []struct {
		name string
		edit func(*Assessment)
	}{
		{"wrong pull", func(a *Assessment) { a.PullNumber = 8 }},
		{"negative suggestion", func(a *Assessment) { a.SuggestedMaxPRFiles = -1 }},
		{"negative maximum", func(a *Assessment) { a.MaxReviewFiles = -1 }},
		{"oversized maximum", func(a *Assessment) { a.MaxReviewFiles = 100001 }},
		{"both limits disabled", func(a *Assessment) { a.SuggestedMaxPRFiles, a.MaxReviewFiles = 0, 0 }},
		{"negative file count", func(a *Assessment) { *a = *Assess(7, Limits{80, 100}, n(-1), n(1), 2) }},
		{"oversized file count", func(a *Assessment) { *a = *Assess(7, Limits{80, 100}, n(2147483648), n(1), 2) }},

		{"more completed than retained", func(a *Assessment) { *a = *Assess(7, Limits{80, 100}, n(96), n(3), 2) }},
		{"negative completed count", func(a *Assessment) { *a = *Assess(7, Limits{80, 100}, n(96), n(-1), 2) }},
		{"tampered message", func(a *Assessment) { a.Message = "Different contextual advice." }},
		{"incorrect suggestion warning", func(a *Assessment) { a.AboveSuggested = false }},
		{"unexpected overage", func(a *Assessment) { a.ExcessFiles = n(1) }},
		{"unavailable plus data", func(a *Assessment) { *a = *Unavailable(7); a.Files = n(0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := valid
			tc.edit(&got)
			if Valid(got, 7) {
				t.Fatalf("Valid accepted inconsistent assessment: %+v", got)
			}
		})
	}
}

func TestValidRejectsNegativeRetainedCountInIsolation(t *testing.T) {
	files := int64(96)
	for _, tc := range []struct {
		retained int64
		valid    bool
	}{{-1, false}, {0, true}, {1, true}} {
		// Unknown completion count leaves no completed-versus-retained
		// relationship that could independently reject the boundary input.
		assessment := Assess(7, Limits{80, 100}, &files, nil, tc.retained)
		if assessment == nil || Valid(*assessment, 7) != tc.valid {
			t.Errorf("retained %d: want valid=%t, got %+v", tc.retained, tc.valid, assessment)
		}
	}
}

func TestRetainedButNotCompletedReviewsKeepHistoricalAdvice(t *testing.T) {
	files, zero := int64(96), int64(0)
	got := Assess(7, Limits{80, 100}, &files, &zero, 2)
	if got == nil || !Valid(*got, 7) || got.RetainedReviews != 2 {
		t.Fatal(got)
	}
	const want = "96 files; suggested maximum PR size 80; maximum review size 100; 4 files remaining. 0 completed reviews (historical). Leave space for further fixes."
	if got.Message != want {
		t.Fatalf("message = %q, want %q", got.Message, want)
	}
}

func TestMessageUsesSingularForOne(t *testing.T) {
	one, three := int64(1), int64(3)
	for _, tc := range []struct {
		files int64
		want  string
	}{
		{one, "1 file; maximum review size 2; 1 file remaining. 1 completed review (historical)."},
		{three, "3 files; maximum review size 2; maximum exceeded by 1 file. 1 completed review (historical)."},
	} {
		got := Assess(7, Limits{Maximum: 2}, &tc.files, &one, 1)
		if got.Message != tc.want || !Valid(*got, 7) {
			t.Fatalf("message = %q, want %q", got.Message, tc.want)
		}
	}
}
