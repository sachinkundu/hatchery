package linear

import "testing"

func TestEvaluateFastTrackCommentOverride(t *testing.T) {
	human := &Actor{ID: "user-1", Name: "Sachin Kundu"}
	bot := &Actor{ID: "app-bot", Name: "Hatchery"}

	cases := []struct {
		name     string
		comments []Comment
		want     bool
	}{
		{
			name:     "no comments keeps fast-track",
			comments: nil,
			want:     false,
		},
		{
			name: "SAC-524 exact comment requests full dev flow",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:19:52Z", User: human, Body: "I think creating a new Choreo should have an initial flow"},
				{ID: "c2", CreatedAt: "2026-12-15T18:20:16Z", User: human, Body: "This issue needs full dev flow cycle"},
			},
			want: true,
		},
		{
			name: "hyphenated full dev-flow request",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "Please run the full dev-flow on this one."},
			},
			want: true,
		},
		{
			name: "do not fast-track or short-circuit",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "Don't short-circuit this — let's do proposal and design."},
			},
			want: true,
		},
		{
			name: "do not use fast track",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "Please don't use fast track here."},
			},
			want: true,
		},
		{
			name: "leading no followed by positive request",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "No, this needs full dev flow."},
			},
			want: true,
		},
		{
			name: "requesting mockup or design review",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "I want to review mockups before code changes."},
			},
			want: true,
		},
		{
			name: "negated full dev flow does not override",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "No need for a full dev flow, keep it small."},
			},
			want: false,
		},
		{
			name: "skip proposal does not override",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "Skip proposal and design here."},
			},
			want: false,
		},
		{
			name: "bot comments are ignored",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", BotActor: bot, Body: "This issue needs full dev flow cycle"},
				{ID: "c2", CreatedAt: "2026-12-15T18:21:00Z", User: bot, Body: "This issue needs full dev flow cycle"},
			},
			want: false,
		},
		{
			name: "later human comment opting back into fast-track wins",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:20:00Z", User: human, Body: "This issue needs full dev flow cycle"},
				{ID: "c2", CreatedAt: "2026-12-15T18:25:00Z", User: human, Body: "Actually, fast-track is fine for this."},
			},
			want: false,
		},
		{
			name: "ordinary product feedback keeps fast-track",
			comments: []Comment{
				{ID: "c1", CreatedAt: "2026-12-15T18:19:52Z", User: human, Body: "Put the card behind an edit button once initial details are filled."},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, excerpt := EvaluateFastTrackCommentOverride(tc.comments, "app-bot")
			if got != tc.want {
				t.Fatalf("EvaluateFastTrackCommentOverride() = (%v, %q), want %v", got, excerpt, tc.want)
			}
			if got && excerpt == "" {
				t.Fatal("expected non-empty excerpt when override is true")
			}
			if !got && excerpt != "" {
				t.Fatalf("expected empty excerpt when override is false, got %q", excerpt)
			}
		})
	}
}
