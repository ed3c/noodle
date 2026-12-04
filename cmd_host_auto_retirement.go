package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
)

func completedGoalRetirementReady(records []admission.Resident) (bool, error) {
	waiting := false
	for _, resident := range records {
		if len(resident.Contexts) != 0 {
			return false, errors.New("original resident effects or consumers unresolved")
		}
		for _, consumer := range resident.ConsumerLeases {
			if consumer.State != "released" {
				return false, errors.New("original resident consumer lease unresolved")
			}
		}
		switch {
		case resident.State == "exited":
		case resident.State == "stopping" && resident.StopRequested != "":
			waiting = true
		default:
			return false, errors.New("original resident effects or consumers unresolved")
		}
	}
	return !waiting, nil
}

func (h *noodleHost) advanceCompletedGoalRetirement() {
	if !h.completedRetirement || len(h.contexts) != 0 || h.shutdown != nil || h.codeOnlyResult != nil {
		return
	}
	records, err := h.residents.Snapshot()
	if err == nil {
		var ready bool
		ready, err = completedGoalRetirementReady(records)
		if err == nil && !ready {
			// The resident waiter will wake the actor after recording process-group exit.
			return
		}
	}
	h.completedRetirement = false
	if err == nil {
		err = h.startCompletedGoalRetirement()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "automatic Goal retirement needs original readback:", err)
	}
}

func (h *noodleHost) startCompletedGoalRetirement() error {
	pool, err := readHostPool(h.rolling.root)
	if err != nil {
		return err
	}
	generation := pool.Generations[h.instanceID]
	if pool.Active != h.instanceID || generation.Preparation == nil {
		return nil
	}
	if err := checkSettledRetirementScope(pool.Owners, nil, "", true); err != nil {
		return err
	}
	if h.budget == nil || generation.Binary != h.binaryPath || generation.SHA != h.binarySHA {
		return errors.New("original Goal Host runtime differs")
	}
	source, _, effects, err := h.budget.ReadPreparation(*generation.Preparation)
	if err != nil {
		return err
	}
	if !effects || source.Purpose != "host-resident" || source.Bindings["host_root"] != h.rolling.root {
		return errors.New("original Goal resident preparation differs")
	}
	goal, err := loopruntime.ReadSessionReadbackFile(source.Bindings["goal_path"], nil)
	if err != nil || goal.SHA256 != source.Bindings["goal_sha256"] {
		return errors.Join(errors.New("original Goal source differs"), err)
	}
	// The same CLI verifies every settled worker and the original resident
	// before effect. Its process group must outlive the Host that it retires.
	child := exec.Command(h.binaryPath, "host", "retire-completed", "--goal-file", goal.Path,
		"--expected-host-instance", h.instanceID, "--apply")
	child.Dir = h.dir
	child.Env = hostBaselineEnvironment(h.dir)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	detachHostProcess(child)
	if err = child.Start(); err != nil {
		return err
	}
	go func() {
		if err := child.Wait(); err != nil {
			fmt.Fprintln(os.Stderr, "automatic Goal retirement needs original readback:", err)
		}
	}()
	return nil
}
