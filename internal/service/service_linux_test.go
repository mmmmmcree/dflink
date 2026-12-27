//go:build linux

package service

import (
	"strings"
	"testing"
)

func TestRenderUserUnitSurvivesGraphicalSessionLogout(t *testing.T) {
	unit := renderUserUnit("slave", "/home/alice/.local/bin/dflink", "/home/alice/.config/dflink")
	if !strings.Contains(unit, "WantedBy=default.target") {
		t.Fatalf("expected WantedBy=default.target in user unit:\n%s", unit)
	}
	if strings.Contains(unit, "PartOf=graphical-session.target") {
		t.Fatalf("user unit must not bind PartOf=graphical-session.target:\n%s", unit)
	}
	if strings.Contains(unit, "WantedBy=graphical-session.target") {
		t.Fatalf("user unit must not use WantedBy=graphical-session.target:\n%s", unit)
	}
	if !strings.Contains(unit, `ExecStart="/home/alice/.local/bin/dflink" slave run --config-dir "/home/alice/.config/dflink"`) {
		t.Fatalf("unexpected ExecStart in user unit:\n%s", unit)
	}
}

func TestRenderSystemUnitOptionsAndEscaping(t *testing.T) {
	unit := renderSystemUnit("slave", `/opt/df "bin"/dflink`, `/home/alice/my%dir`, "alice", "/home/alice", true)
	for _, want := range []string{
		"WantedBy=multi-user.target",
		"User=alice",
		"SupplementaryGroups=input",
		"Environment=DFLINK_SYSTEM_SERVICE=1",
		`Environment="HOME=/home/alice"`,
		`ExecStart="/opt/df \"bin\"/dflink" slave run --config-dir "/home/alice/my%%dir"`,
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("expected %q in system unit:\n%s", want, unit)
		}
	}

	noInput := renderSystemUnit("slave", "/usr/local/bin/dflink", "/home/alice/.config/dflink", "alice", "/home/alice", false)
	if strings.Contains(noInput, "SupplementaryGroups=input") {
		t.Fatalf("unexpected SupplementaryGroups=input when addInputGroup=false:\n%s", noInput)
	}

	rootUnit := renderSystemUnit("slave", "/usr/local/bin/dflink", "/root/.config/dflink", "root", "/root", true)
	if strings.Contains(rootUnit, "SupplementaryGroups=input") {
		t.Fatalf("unexpected SupplementaryGroups=input for root:\n%s", rootUnit)
	}
}
