package tokenmonitor

import (
	"strings"
	"testing"
)

func TestResolveCaps(t *testing.T) {
	defaults := Caps{Soft: 250000, Wrap: 290000, Force: 300000}
	cases := []struct {
		name string
		env  CapSettings
		file CapSettings
		want Caps
		// wantErr lists a substring per expected complaint.
		wantErr []string
	}{
		{name: "nothing set", want: defaults},
		{
			name: "toml only",
			file: CapSettings{Soft: "650000", Wrap: "720000", Force: "750_000"},
			want: Caps{650000, 720000, 750000},
		},
		{
			name: "env over toml",
			env:  CapSettings{Soft: "100000", Wrap: "200000", Force: "210000"},
			file: CapSettings{Soft: "650000", Wrap: "720000", Force: "750000"},
			want: Caps{100000, 200000, 210000},
		},
		{
			name: "env over toml per cap",
			env:  CapSettings{Wrap: "730000"},
			file: CapSettings{Soft: "650000", Wrap: "720000", Force: "750000"},
			want: Caps{650000, 730000, 750000},
		},
		{name: "force only toml", file: CapSettings{Force: "750000"}, want: Caps{700000, 740000, 750000}},
		{name: "force only env", env: CapSettings{Force: "750000"}, want: Caps{700000, 740000, 750000}},
		{name: "force only below default", file: CapSettings{Force: "180000"}, want: Caps{130000, 170000, 180000}},
		{name: "force just above the soft gap", file: CapSettings{Force: "50001"}, want: Caps{1, 40001, 50001}},
		{name: "force at the soft gap", file: CapSettings{Force: "50000"}, want: Caps{41666, 48333, 50000}},
		{name: "small force", file: CapSettings{Force: "30"}, want: Caps{25, 29, 30}},
		{
			name:    "force too small to split",
			file:    CapSettings{Force: "1"},
			want:    defaults,
			wantErr: []string{"soft < wrap < force, got 0 / 0 / 1"},
		},
		{name: "explicit soft, derived wrap", file: CapSettings{Soft: "500000", Force: "750000"}, want: Caps{500000, 740000, 750000}},
		{name: "explicit wrap, derived soft", env: CapSettings{Wrap: "745000"}, file: CapSettings{Force: "750000"}, want: Caps{700000, 745000, 750000}},
		{name: "derived soft stays under a low wrap", file: CapSettings{Wrap: "600000", Force: "750000"}, want: Caps{560000, 600000, 750000}},
		{name: "wrap only lowered", env: CapSettings{Wrap: "150000"}, want: Caps{110000, 150000, 300000}},
		{name: "wrap only lowered under the gap", file: CapSettings{Wrap: "29000"}, want: Caps{25000, 29000, 300000}},
		{name: "soft only", file: CapSettings{Soft: "100000"}, want: Caps{100000, 290000, 300000}},
		{
			name:    "non-integer",
			file:    CapSettings{Force: "750k"},
			want:    defaults,
			wantErr: []string{`token_force = "750k" ignored`},
		},
		{
			name:    "zero",
			file:    CapSettings{Soft: "0"},
			want:    defaults,
			wantErr: []string{`token_soft = "0" ignored`},
		},
		{
			name:    "negative",
			env:     CapSettings{Wrap: "-5"},
			want:    defaults,
			wantErr: []string{`$SPORE_COORDINATOR_TOKEN_WRAP = "-5" ignored`},
		},
		{
			name:    "empty toml value",
			file:    CapSettings{Soft: `""`},
			want:    defaults,
			wantErr: []string{"token_soft"},
		},
		{
			name:    "bad env falls back to toml",
			env:     CapSettings{Force: "lots"},
			file:    CapSettings{Force: "750000"},
			want:    Caps{700000, 740000, 750000},
			wantErr: []string{`$SPORE_COORDINATOR_TOKEN_FORCE = "lots" ignored`},
		},
		{
			name:    "bad toml reported under a good env",
			env:     CapSettings{Force: "750000"},
			file:    CapSettings{Force: "lots"},
			want:    Caps{700000, 740000, 750000},
			wantErr: []string{`token_force = "lots" ignored`},
		},
		{
			name:    "wrap above default force",
			file:    CapSettings{Wrap: "720000"},
			want:    defaults,
			wantErr: []string{"got 250000 / 720000 / 300000"},
		},
		{
			name:    "soft above wrap",
			file:    CapSettings{Soft: "750000", Wrap: "600000", Force: "800000"},
			want:    defaults,
			wantErr: []string{"got 750000 / 600000 / 800000: using 250000 / 290000 / 300000"},
		},
		{
			name:    "equal caps",
			file:    CapSettings{Soft: "290000"},
			want:    Caps{240000, 280000, 290000},
			wantErr: []string{"got 290000 / 290000 / 300000"},
		},
		{
			name:    "bad order keeps a lower force",
			file:    CapSettings{Soft: "175000", Force: "180000"},
			want:    Caps{125000, 165000, 175000},
			wantErr: []string{"got 175000 / 170000 / 180000: using 125000 / 165000 / 175000"},
		},
		{
			name:    "bad order never raises low caps",
			file:    CapSettings{Soft: "160000", Wrap: "150000"},
			want:    Caps{100000, 140000, 150000},
			wantErr: []string{"got 160000 / 150000 / 300000: using 100000 / 140000 / 150000"},
		},
		{
			name:    "bad order ignores a units typo",
			file:    CapSettings{Soft: "160000", Wrap: "720"},
			want:    Caps{110000, 150000, 160000},
			wantErr: []string{"got 160000 / 720 / 300000"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SoftCapEnv, tc.env.Soft)
			t.Setenv(WrapCapEnv, tc.env.Wrap)
			t.Setenv(ForceCapEnv, tc.env.Force)
			got, err := ResolveCaps(tc.file)
			if got != tc.want {
				t.Errorf("caps = %+v, want %+v", got, tc.want)
			}
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("no error, want %q", tc.wantErr)
			}
			if lines := strings.Split(err.Error(), "\n"); len(lines) != len(tc.wantErr) {
				t.Errorf("got %d complaints, want %d: %v", len(lines), len(tc.wantErr), err)
			}
			for _, w := range tc.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
		})
	}
}
