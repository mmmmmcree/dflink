package main

import (
	"flag"
	"testing"
)

func TestParseFlagsWithPositionals(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantPos  []string
		wantDir  string
		wantHard bool
	}{
		{
			name:     "flags after positional",
			args:     []string{"192.168.1.50", "--hard-reset", "--config-dir", "/tmp/c"},
			wantPos:  []string{"192.168.1.50"},
			wantDir:  "/tmp/c",
			wantHard: true,
		},
		{
			name:     "flags before positional",
			args:     []string{"--config-dir", "/tmp/c", "--hard-reset", "192.168.1.50"},
			wantPos:  []string{"192.168.1.50"},
			wantDir:  "/tmp/c",
			wantHard: true,
		},
		{
			name:     "mixed with equals syntax",
			args:     []string{"--config-dir=/tmp/c", "macbook", "--hard-reset"},
			wantPos:  []string{"macbook"},
			wantDir:  "/tmp/c",
			wantHard: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tc.name, flag.ContinueOnError)
			dir := fs.String("config-dir", "", "")
			hard := fs.Bool("hard-reset", false, "")
			pos, err := parseFlagsWithPositionals(fs, tc.args)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(pos) != len(tc.wantPos) || pos[0] != tc.wantPos[0] {
				t.Fatalf("pos mismatch: want %v got %v", tc.wantPos, pos)
			}
			if *dir != tc.wantDir || *hard != tc.wantHard {
				t.Fatalf("flags mismatch: dir=%q hard=%v", *dir, *hard)
			}
		})
	}
}

func TestParseFlagsWithNegativeCoords(t *testing.T) {
	fs := flag.NewFlagSet("layout", flag.ContinueOnError)
	posFlag := fs.String("position", "", "")
	pos, err := parseFlagsWithPositionals(fs, []string{"macbook", "-1,0", "--position", "-2,1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pos) != 2 || pos[0] != "macbook" || pos[1] != "-1,0" {
		t.Fatalf("unexpected positionals: %v", pos)
	}
	if *posFlag != "-2,1" {
		t.Fatalf("expected --position=-2,1, got %q", *posFlag)
	}

	fs2 := flag.NewFlagSet("layout2", flag.ContinueOnError)
	pos2, err := parseFlagsWithPositionals(fs2, []string{"macbook", "(-1,0)"})
	if err != nil || len(pos2) != 2 || pos2[1] != "(-1,0)" {
		t.Fatalf("unexpected paren coord parse: pos=%v err=%v", pos2, err)
	}
}
