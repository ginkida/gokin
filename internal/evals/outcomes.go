package evals

import (
	"fmt"
	"path/filepath"
)

type OutcomeProfile struct {
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	EngineMode string `json:"engine_mode"`
}

type OutcomePair struct {
	Scenario       string `json:"scenario"`
	Trial          int    `json:"trial"`
	BaselinePassed bool   `json:"baseline_passed"`
	CurrentPassed  bool   `json:"current_passed"`
}

type OutcomeComparison struct {
	Baseline       OutcomeProfile `json:"baseline"`
	Current        OutcomeProfile `json:"current"`
	BaselinePassed int            `json:"baseline_passed"`
	CurrentPassed  int            `json:"current_passed"`
	Pairs          []OutcomePair  `json:"pairs"`
}

type outcomeKey struct {
	scenario string
	trial    int
}

// CompareOutcomes pairs runs on identical fixture, prompt and verification
// contracts. Each input may use a different provider, model and engine.
func CompareOutcomes(
	manifest *Manifest, fixturesRoot string, scenarioIDs []string, baseline, current []Result,
) (OutcomeComparison, error) {
	scenarios, err := selectScenarios(manifest.Scenarios, scenarioIDs)
	if err != nil {
		return OutcomeComparison{}, err
	}
	base, baseProfile, trials, err := indexOutcomeRun(baseline)
	if err != nil {
		return OutcomeComparison{}, fmt.Errorf("baseline: %w", err)
	}
	candidate, currentProfile, candidateTrials, err := indexOutcomeRun(current)
	if err != nil {
		return OutcomeComparison{}, fmt.Errorf("current: %w", err)
	}
	if trials != candidateTrials {
		return OutcomeComparison{}, fmt.Errorf("trial counts differ: baseline %d, current %d", trials, candidateTrials)
	}
	comparison := OutcomeComparison{Baseline: baseProfile, Current: currentProfile}
	for _, scenario := range scenarios {
		fixture, err := snapshotFiles(filepath.Join(fixturesRoot, filepath.FromSlash(scenario.Fixture)))
		if err != nil {
			return OutcomeComparison{}, fmt.Errorf("snapshot fixture for %s: %w", scenario.ID, err)
		}
		wantHash := scenarioSpecHash(scenario, fixture)
		for trial := 1; trial <= trials; trial++ {
			key := outcomeKey{scenario.ID, trial}
			before, after := base[key], candidate[key]
			if before.ScenarioID == "" || after.ScenarioID == "" {
				return OutcomeComparison{}, fmt.Errorf("missing result for %s, trial %d", scenario.ID, trial)
			}
			if before.ScenarioSpecHash != wantHash || after.ScenarioSpecHash != wantHash {
				return OutcomeComparison{}, fmt.Errorf("scenario or fixture changed for %s, trial %d", scenario.ID, trial)
			}
			a, err := measuredOutcome(scenario, before)
			if err != nil {
				return OutcomeComparison{}, fmt.Errorf("baseline %s, trial %d: %w", scenario.ID, trial, err)
			}
			b, err := measuredOutcome(scenario, after)
			if err != nil {
				return OutcomeComparison{}, fmt.Errorf("current %s, trial %d: %w", scenario.ID, trial, err)
			}
			comparison.Pairs = append(comparison.Pairs, OutcomePair{
				Scenario: scenario.ID, Trial: trial, BaselinePassed: a, CurrentPassed: b,
			})
			if a {
				comparison.BaselinePassed++
			}
			if b {
				comparison.CurrentPassed++
			}
		}
	}
	if len(comparison.Pairs) != len(base) || len(comparison.Pairs) != len(candidate) {
		return OutcomeComparison{}, fmt.Errorf("results contain rows outside the selected scenarios")
	}
	return comparison, nil
}

func indexOutcomeRun(rows []Result) (map[outcomeKey]Result, OutcomeProfile, int, error) {
	if len(rows) == 0 {
		return nil, OutcomeProfile{}, 0, fmt.Errorf("no result rows")
	}
	first := rows[0]
	profile := OutcomeProfile{first.Provider, first.Model, first.EngineMode}
	trials := max(1, first.TrialCount)
	index := make(map[outcomeKey]Result, len(rows))
	for _, row := range rows {
		if (OutcomeProfile{row.Provider, row.Model, row.EngineMode}) != profile ||
			row.TrialCount != first.TrialCount || row.RunSpecHash != first.RunSpecHash || !validSHA256Hex(row.RunSpecHash) {
			return nil, profile, 0, fmt.Errorf("expected one recorded run and one provider/model/engine profile per input")
		}
		key := outcomeKey{row.ScenarioID, max(1, row.Trial)}
		if _, exists := index[key]; exists {
			return nil, profile, 0, fmt.Errorf("duplicate result for %s, trial %d", key.scenario, key.trial)
		}
		index[key] = row
	}
	return index, profile, trials, nil
}

func measuredOutcome(scenario Scenario, result Result) (bool, error) {
	if result.Status != "passed" && result.Status != "failed" {
		return false, fmt.Errorf("scenario did not execute (%s)", result.Status)
	}
	if result.FaultProfile != "" || result.Metadata["change_snapshot"] != "post_agent" {
		return false, fmt.Errorf("expected a normal run with file changes captured before verification")
	}
	if result.Error != "" || !result.Agent.Success || result.Agent.ExitCode != 0 {
		return false, fmt.Errorf("agent process did not complete successfully")
	}
	if len(scenario.VerificationCommands) == 0 || len(result.Verification) != len(scenario.VerificationCommands) {
		return false, fmt.Errorf("independent verification is incomplete")
	}
	passed := agentDeliveredAnswer(result)
	for i, command := range result.Verification {
		if command.Command != scenario.VerificationCommands[i] || command.Success != (command.ExitCode == 0) {
			return false, fmt.Errorf("verification command %d has inconsistent evidence", i+1)
		}
		if command.ExitCode < 0 || command.ExitCode == 126 || command.ExitCode == 127 {
			return false, fmt.Errorf("verification command %d did not complete normally", i+1)
		}
		passed = passed && command.Success
	}
	metrics := make(map[string]bool)
	scoreOutcomeAssertions(metrics, scenario, result)
	return passed && behavioralAssertionsSatisfied(metrics), nil
}
