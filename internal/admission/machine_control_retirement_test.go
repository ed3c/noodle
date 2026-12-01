//go:build darwin || linux

package admission

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRetireTaskPreparationRequiresExactUnenteredLifetime(t *testing.T) {
	root := capacityFixtureRoot(t)
	claim, source := capacityFixtureClaim(root), preparationFixtureSource(root)
	directory := filepath.Join(root, "control")
	control := filepath.Join(directory, "checkout")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	source.Bindings["host_root"], source.Bindings["control_root"] = root, control
	b := preparationFixture(t, filepath.Join(root, "machine"), claim)
	ref, err := b.reservePreparation(source, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.StartPreparationEffects(ref); err != nil {
		t.Fatal(err)
	}
	blocked := errors.New("checkout proof failed")
	if held, err := b.RetireTaskPreparation(ref, source.Bindings, true, func(held bool) error {
		if !held {
			t.Fatal("original lease absent")
		}
		return blocked
	}); !held || !errors.Is(err, blocked) {
		t.Fatalf("unproven removal unexpectedly settled: %v %v", held, err)
	}
	if _, _, effects, err := b.ReadPreparation(ref); err != nil || !effects {
		t.Fatal("unproven removal discarded the preparation", effects, err)
	}
	if held, err := b.RetireTaskPreparation(ref, source.Bindings, true, func(held bool) error {
		if !held {
			t.Fatal("original lease absent")
		}
		return os.WriteFile(TaskPreparationRetirementPath(control), []byte("verified removal intent"), 0600)
	}); !held || err != nil {
		t.Fatal("verified preparation not returned", held, err)
	}
	if _, _, _, err := b.ReadPreparation(ref); err == nil {
		t.Fatal("returned lease still held")
	}
	if _, err := b.reservePreparation(source, claim); err == nil {
		t.Fatal("retired control could reserve a new lease")
	}
	if held, err := b.RetireTaskPreparation(ref, source.Bindings, false, func(held bool) error {
		if held {
			t.Fatal("retry reintroduced lease")
		}
		return nil
	}); held || err != nil {
		t.Fatal("original release did not read back", held, err)
	}
}

func TestRetireTaskPreparationRefusesEnteredOrForeignLifetime(t *testing.T) {
	root := capacityFixtureRoot(t)
	claim, source := capacityFixtureClaim(root), preparationFixtureSource(root)
	source.Bindings["host_root"], source.Bindings["control_root"] = root, filepath.Join(root, "checkout")
	b := preparationFixture(t, filepath.Join(root, "machine"), claim)
	ref, err := b.reservePreparation(source, claim)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.StartPreparationEffects(ref); err != nil {
		t.Fatal(err)
	}
	apply := func(bool) error {
		t.Fatal("retirement reached checkout effects for a refused lease")
		return nil
	}
	if _, err := b.RetireTaskPreparation(ref, map[string]string{"host_root": root, "control_root": source.Bindings["control_root"], "task": "different"}, true, apply); err == nil {
		t.Fatal("different task source was accepted")
	}
	if err = b.BindPreparation(ref, "original-context", "original-order", "openshell"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RetireTaskPreparation(ref, source.Bindings, true, apply); err == nil {
		t.Fatal("entered preparation was accepted")
	}
}
