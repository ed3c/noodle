package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/poteto/noodle/internal/admission"
	loopruntime "github.com/poteto/noodle/runtime"
)

type machineRetirementOwner struct {
	library    string
	root       string
	goal       loopruntime.SessionReadbackFileRef
	generation hostGeneration
}

func isVisibleNoodle(executable string) bool {
	name := filepath.Base(executable)
	return name == "noodle" || strings.HasPrefix(name, "noodle-source-upgrade-")
}

// The census joins observed processes to existing Goal selections. Only the
// original single-Host retirement owner can offer an effectful continuation.
func readMachineHostRetirement(
	ctx context.Context, roots []string, executable string,
	observe func(context.Context) ([]admission.ProcessObservation, error),
	retire func(context.Context, string, string, string, string, bool, emptyHostRetirementNative) (map[string]any, error),
) (map[string]any, error) {
	processes, err := observe(ctx)
	if err != nil {
		return nil, err
	}
	owners := make(map[int][]machineRetirementOwner)
	var catalogErr error
	for _, root := range roots {
		observed, err := machineRetirementOwners(root, processes)
		if err != nil && !os.IsNotExist(err) {
			catalogErr = errors.Join(catalogErr, err)
		}
		for pid, bindings := range observed {
			owners[pid] = append(owners[pid], bindings...)
		}
	}
	rows := make([]map[string]any, 0)
	var rssKiB int64
	for _, process := range processes {
		bindings := owners[process.PID]
		if process.PID == os.Getpid() || len(bindings) == 0 && !isVisibleNoodle(process.Executable) {
			continue
		}
		rssKiB += process.RSSKiB
		row := map[string]any{"process": process, "status": "needs_owner_readback"}
		rows = append(rows, row)
		if len(bindings) != 1 {
			row["reason"] = "original live Goal Host binding missing or ambiguous"
			continue
		}
		bound := bindings[0]
		root, err := selectGoalHostStateRoot(roots, bound.goal)
		if err != nil || root != bound.library {
			row["reason"] = "original Goal Host root is unresolved"
			continue
		}
		row["host_root"], row["host_instance_id"], row["goal"] = bound.root, bound.generation.ID, bound.goal
		readCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		receipt, err := retire(readCtx, root, bound.goal.Path, bound.generation.ID, executable, false, nativeEmptyHostRetirement())
		cancel()
		if value, ok := receipt["status"].(string); ok {
			row["status"] = value
		}
		if err != nil {
			row["reason"] = err.Error()
			continue
		}
		if receipt["host_root"] != bound.root || receipt["host_instance_id"] != bound.generation.ID {
			row["status"], row["reason"] = "needs_owner_readback", "original retirement receipt differs from the observed Host"
			continue
		}
		for _, field := range []string{"commits", "lease_returned", "process_group_absent", "runtime_disk_bytes"} {
			if value, ok := receipt[field]; ok {
				row[field] = value
			}
		}
		if row["status"] == "eligible" || row["status"] == "unknown" {
			if next := receipt["next"]; next != nil {
				row["next"] = next
			}
		}
	}
	result := map[string]any{"schema": 1, "owner": "noodle.swap-manager", "scope": "visible_noodle_processes",
		"status": "observed", "process_count": len(rows), "rss_kib": rssKiB, "processes": rows,
		"effects": []string{}}
	if catalogErr != nil {
		result["catalog_problem"] = catalogErr.Error()
	}
	return result, nil
}

func machineRetirementOwners(root string, processes []admission.ProcessObservation) (map[int][]machineRetirementOwner, error) {
	owners := map[int][]machineRetirementOwner{}
	visible := make(map[int]admission.ProcessObservation, len(processes))
	for _, process := range processes {
		if process.UID != nil && *process.UID == os.Getuid() {
			visible[process.PID] = process
		}
	}
	directory := filepath.Join(root, "goals")
	entries, err := os.ReadDir(directory)
	if err != nil {
		return owners, err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		var selected goalHostSelection
		if _, err := loopruntime.ReadSessionReadbackFile(path, &selected); err != nil ||
			(selected.Schema != 1 && selected.Schema != 2) || selected.Goal.Path == "" || path != goalSelectionPath(root, selected.Goal) {
			continue
		}
		candidates := []goalHostSelection{selected}
		for _, previous := range selected.Previous {
			if isRetirementHistory(root, selected, previous) {
				candidates = append(candidates, previous)
			}
		}
		for _, candidate := range candidates {
			if physical, err := filepath.EvalSymlinks(candidate.Root); err != nil || physical != candidate.Root ||
				filepath.Dir(candidate.Root) != filepath.Join(root, "h") {
				continue
			}
			pool, err := readHostPool(candidate.Root)
			if err != nil {
				continue
			}
			generation := pool.Generations[pool.Active]
			if candidate.Phase == "retiring" && pool.Active == "" && len(pool.Generations) == 1 {
				for _, original := range pool.Generations {
					generation = original
				}
			}
			if process, ok := visible[generation.Process.PID]; ok && generation.ID != "" &&
				generation.Process.SessionID == generation.ID && process.Executable == generation.Binary {
				owners[process.PID] = append(owners[process.PID], machineRetirementOwner{root, candidate.Root, candidate.Goal, generation})
			}
		}
	}
	return owners, nil
}
