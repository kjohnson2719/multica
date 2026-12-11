package service

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func placementUUID(n byte) pgtype.UUID {
	var b [16]byte
	b[15] = n
	return pgtype.UUID{Bytes: b, Valid: true}
}

var placementEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func teamCand(n byte, daemon string, active, queued, capacity int) PoolCandidate {
	return PoolCandidate{
		RuntimeID: placementUUID(n), DaemonID: daemon, PoolRole: "team", Online: true,
		LastSeenAt: placementEpoch, MachineActive: active, MachineQueued: queued, MachineCapacity: capacity,
	}
}

func personalCand(n byte, daemon string, owner pgtype.UUID, active, capacity int) PoolCandidate {
	return PoolCandidate{
		RuntimeID: placementUUID(n), OwnerID: owner, DaemonID: daemon, PoolRole: "personal", Online: true,
		LastSeenAt: placementEpoch, MachineActive: active, MachineCapacity: capacity,
	}
}

func mustPlace(t *testing.T, in PlacementInput) PlacementDecision {
	t.Helper()
	d, err := choosePlacement(in)
	if err != nil {
		t.Fatalf("choosePlacement: %v", err)
	}
	return d
}

func TestChoosePlacementHomeRuntimeEvenIfBusy(t *testing.T) {
	home := teamCand(1, "d1", 4, 0, 4)
	idle := teamCand(2, "d2", 0, 0, 4)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{idle, home}, HomeRuntimeID: home.RuntimeID})
	if d.RuntimeID != home.RuntimeID || d.Rule != PlacementHomeRuntime {
		t.Fatalf("got %+v, want home runtime", d)
	}
}

func TestChoosePlacementOfflineHomeStillChosen(t *testing.T) {
	home := teamCand(1, "d1", 0, 0, 4)
	home.Online = false
	other := teamCand(2, "d2", 0, 0, 4)
	in := PlacementInput{Candidates: []PoolCandidate{home, other}, HomeRuntimeID: home.RuntimeID}
	d := mustPlace(t, in)
	if d.RuntimeID != home.RuntimeID || d.Rule != PlacementHomeRuntime {
		t.Fatalf("got %+v, want offline home runtime", d)
	}
	in.ExcludeDaemonIDs = []string{"d1"}
	d = mustPlace(t, in)
	if d.RuntimeID != other.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("excluded home: got %+v, want team", d)
	}
}

func TestChoosePlacementFreshSessionSkipsHome(t *testing.T) {
	home := teamCand(1, "d1", 4, 0, 4)
	idle := teamCand(2, "d2", 0, 0, 4)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{home, idle}, HomeRuntimeID: home.RuntimeID, FreshSession: true})
	if d.RuntimeID != idle.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("got %+v, want idle team", d)
	}
}

func TestChoosePlacementIssueMachineOnlyWithFreeCapacity(t *testing.T) {
	issue := teamCand(1, "issue-d", 4, 0, 4)
	other := teamCand(2, "other-d", 3, 0, 20)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{issue, other}, IssueDaemonID: "issue-d"})
	if d.RuntimeID != other.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("full issue machine: got %+v, want team fallback", d)
	}
	issue.MachineActive = 3
	d = mustPlace(t, PlacementInput{Candidates: []PoolCandidate{issue, other}, IssueDaemonID: "issue-d"})
	if d.RuntimeID != issue.RuntimeID || d.Rule != PlacementIssueMachine {
		t.Fatalf("free issue machine: got %+v, want issue machine", d)
	}
}

func TestChoosePlacementPersonalBeforeTeam(t *testing.T) {
	user := placementUUID(100)
	personal := personalCand(1, "d1", user, 4, 4) // busy, still preferred
	team := teamCand(2, "d2", 0, 0, 20)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{team, personal}, OriginatorUserID: user})
	if d.RuntimeID != personal.RuntimeID || d.Rule != PlacementPersonal {
		t.Fatalf("got %+v, want personal", d)
	}
}

func TestChoosePlacementNeverUsesOtherUsersPersonalMachine(t *testing.T) {
	user, other := placementUUID(100), placementUUID(101)
	theirs := personalCand(1, "d1", other, 0, 20)
	team := teamCand(2, "d2", 5, 0, 20)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{theirs, team}, OriginatorUserID: user})
	if d.RuntimeID != team.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("got %+v, want team", d)
	}
}

func TestChoosePlacementNoOriginatorTeamOnly(t *testing.T) {
	user := placementUUID(100)
	personal := personalCand(1, "d1", user, 0, 20)
	if _, err := choosePlacement(PlacementInput{Candidates: []PoolCandidate{personal}}); !errors.Is(err, ErrNoPoolMachine) {
		t.Fatalf("err = %v, want ErrNoPoolMachine", err)
	}
}

func TestChoosePlacementSkipsPersonalHomeWithoutOriginator(t *testing.T) {
	user := placementUUID(100)
	home := personalCand(1, "d1", user, 0, 20)
	team := teamCand(2, "d2", 0, 0, 20)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{home, team}, HomeRuntimeID: home.RuntimeID})
	if d.RuntimeID != team.RuntimeID || d.Rule != PlacementTeam {
		t.Fatalf("got %+v, want team", d)
	}
}

func TestChoosePlacementLeastLoadedTeam(t *testing.T) {
	big := teamCand(1, "d1", 3, 0, 20)  // 0.15
	small := teamCand(2, "d2", 1, 0, 4) // 0.25
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{small, big}})
	if d.RuntimeID != big.RuntimeID {
		t.Fatalf("got %+v, want 3/20 machine", d)
	}
}

func TestChoosePlacementDefaultCapacity(t *testing.T) {
	// Same absolute load, different capacity: the ratio must use MachineCapacity.
	a := teamCand(1, "d1", 2, 0, 4)  // 0.5
	b := teamCand(2, "d2", 2, 0, 20) // 0.1
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{a, b}})
	if d.RuntimeID != b.RuntimeID {
		t.Fatalf("got %+v, want the larger machine", d)
	}
}

func TestChoosePlacementTeamTieBreaks(t *testing.T) {
	a := teamCand(3, "d1", 1, 1, 10) // 0.2, queued 1
	b := teamCand(2, "d2", 2, 0, 10) // 0.2, queued 0
	c := teamCand(1, "d3", 2, 0, 10) // 0.2, queued 0, lower id
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{a, b, c}})
	if d.RuntimeID != c.RuntimeID {
		t.Fatalf("got %v, want lowest queued then lowest id (%v)", d.RuntimeID, c.RuntimeID)
	}
}

func TestChoosePlacementParkedWhenAllOffline(t *testing.T) {
	user := placementUUID(100)
	older := teamCand(1, "d1", 0, 0, 20)
	older.Online = false
	newer := teamCand(2, "d2", 0, 0, 20)
	newer.Online = false
	newer.LastSeenAt = placementEpoch.Add(time.Hour)
	theirs := personalCand(3, "d3", placementUUID(101), 0, 20)
	theirs.Online = false
	theirs.LastSeenAt = placementEpoch.Add(2 * time.Hour)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{older, newer, theirs}, OriginatorUserID: user})
	if d.RuntimeID != newer.RuntimeID || d.Rule != PlacementParked {
		t.Fatalf("got %+v, want parked on most recently seen usable candidate", d)
	}
}

func TestChoosePlacementNoCandidates(t *testing.T) {
	if _, err := choosePlacement(PlacementInput{}); !errors.Is(err, ErrNoPoolMachine) {
		t.Fatalf("err = %v, want ErrNoPoolMachine", err)
	}
}

func TestChoosePlacementExcludesDaemons(t *testing.T) {
	home := teamCand(1, "bad", 0, 0, 20)
	good := teamCand(2, "good", 5, 0, 20)
	d := mustPlace(t, PlacementInput{
		Candidates: []PoolCandidate{home, good}, HomeRuntimeID: home.RuntimeID, ExcludeDaemonIDs: []string{"bad"},
	})
	if d.RuntimeID != good.RuntimeID {
		t.Fatalf("got %+v, want non-excluded", d)
	}
	_, err := choosePlacement(PlacementInput{Candidates: []PoolCandidate{home}, ExcludeDaemonIDs: []string{"bad"}})
	if !errors.Is(err, ErrNoPoolMachine) {
		t.Fatalf("err = %v, want ErrNoPoolMachine", err)
	}
}

func TestChoosePlacementLocalDirectoryRestricts(t *testing.T) {
	has := teamCand(1, "d1", 10, 0, 20)
	has.HasLocalDirectory = true
	lacks := teamCand(2, "d2", 0, 0, 20)
	d := mustPlace(t, PlacementInput{Candidates: []PoolCandidate{lacks, has}, RequireLocalDirectory: true})
	if d.RuntimeID != has.RuntimeID {
		t.Fatalf("got %+v, want local-directory machine", d)
	}
	_, err := choosePlacement(PlacementInput{Candidates: []PoolCandidate{lacks}, RequireLocalDirectory: true})
	if !errors.Is(err, ErrNoLocalDirectoryMachine) {
		t.Fatalf("err = %v, want ErrNoLocalDirectoryMachine", err)
	}
}
