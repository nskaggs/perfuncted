package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

const screenOnlyReason = "screen found a promising gain; confirmation disabled"

type screenOptions struct {
	InputOnly   bool           `json:"batch_input_only"`
	CommandArgs commandOptions `json:"command_args,omitempty"`
}

// reuseScreen admits fresh confirmation against the original declared screen.
// A screen receipt identifies the exact source, binaries, fixtures and gate
// policy. Changing any of those requires screening again.
func reuseScreen(path string, current *report, cases selection, trials int) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var previous report
	if err := json.Unmarshal(raw, &previous); err != nil {
		return fmt.Errorf("read screen receipt: %w", err)
	}
	if previous.Verdict != "inconclusive" || previous.Reason != screenOnlyReason ||
		len(previous.Confirm) != 0 || previous.ScreenOptions == nil {
		return errors.New("the retained decision must be an eligible screen-only run")
	}
	if err := validateScreenPolicy(previous, current, len(cases)); err != nil {
		return err
	}
	if err := validateScreenRows(previous.Screen, cases, trials); err != nil {
		return err
	}
	if regressionIndex(previous.Screen) >= 0 || !slices.ContainsFunc(previous.Screen, func(row comparison) bool {
		return current.GainCases.includes(row.Workload) && row.Delta < -current.Gain
	}) {
		return errors.New("the retained screen did not qualify for confirmation")
	}
	current.Screen = previous.Screen
	current.ScreenEvidence = path
	return nil
}

func screenIdentityMatches(previous, current report) bool {
	return previous.Revision == current.Revision && maps.Equal(previous.Binaries, current.Binaries) &&
		maps.Equal(previous.Fixture, current.Fixture) && maps.Equal(previous.KWinSettings, current.KWinSettings)
}

func validateScreenPolicy(previous report, current *report, count int) error {
	oldPolicy, newPolicy := previous.MaxCPUPressureDelta, current.MaxCPUPressureDelta
	if !screenIdentityMatches(previous, *current) ||
		previous.SharedHost != current.SharedHost || previous.Gain != current.Gain || previous.Regress != current.Regress ||
		!slices.Equal(previous.GainCases, current.GainCases) ||
		(oldPolicy == nil) != (newPolicy == nil) || oldPolicy != nil && *oldPolicy != *newPolicy ||
		current.ScreenOptions == nil || previous.ScreenOptions.InputOnly != current.ScreenOptions.InputOnly ||
		!slices.Equal(previous.ScreenOptions.CommandArgs, current.ScreenOptions.CommandArgs) ||
		len(previous.Screen) != count {
		return errors.New("the screen receipt differs from the requested source, executables, fixtures or decision policy")
	}
	return nil
}

func validateScreenRows(rows []comparison, cases selection, trials int) error {
	for i, row := range rows {
		if row.Workload != cases[i] || row.Trials != trials || row.Pairs != trials ||
			row.Stage != "screen" || row.Issue != "" || row.Failed {
			return errors.New("the screen receipt lacks the requested complete workload results")
		}
	}
	return nil
}
