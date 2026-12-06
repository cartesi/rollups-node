// (c) Cartesi and individual authors (see AUTHORS)
// SPDX-License-Identifier: Apache-2.0 (see LICENSE)

package model

import "fmt"

const (
	// TournamentLevelCount is the number of tournament levels supported by the node.
	TournamentLevelCount uint64 = 2
	// Smaller steps put the root height above 63. Root positions use uint64 shifts.
	MinPRTRootLog2Step uint64 = 29
	// Larger steps give a leaf span longer than the release table, the largest measured span.
	MaxPRTRootLog2Step uint64 = 38

	log2UarchCyclesPerStateHashEntry = Log2MaxUarchCyclesPerMCycle + Log2MCyclesPerStateHashEntry
	// MaxPRTBundleHeight is the bundle height at the smallest supported root log2step.
	MaxPRTBundleHeight = log2UarchCyclesPerStateHashEntry - MinPRTRootLog2Step
	// MinPRTBundleHeight is the bundle height at the largest supported root log2step.
	MinPRTBundleHeight = log2UarchCyclesPerStateHashEntry - MaxPRTRootLog2Step
)

// PRTLayout gives the sampling and tournament dimensions for a checked root log2step.
// Construct a layout with NewPRTLayout before reading dimensions.
type PRTLayout struct {
	rootLog2Step uint64
}

func NewPRTLayout(rootLog2Step uint64) (PRTLayout, error) {
	if rootLog2Step < MinPRTRootLog2Step || rootLog2Step > MaxPRTRootLog2Step {
		return PRTLayout{}, fmt.Errorf("root log2step %d is outside %d–%d",
			rootLog2Step, MinPRTRootLog2Step, MaxPRTRootLog2Step)
	}
	return PRTLayout{rootLog2Step: rootLog2Step}, nil
}

func (a *Application) PRTLayout() (PRTLayout, error) {
	if !a.IsDaveConsensus() || a.PRTRootLog2Step == nil {
		return PRTLayout{}, fmt.Errorf("application %s has no PRT root log2step", a.Name)
	}
	layout, err := NewPRTLayout(*a.PRTRootLog2Step)
	if err != nil {
		return PRTLayout{}, fmt.Errorf("application %s: %w", a.Name, err)
	}
	return layout, nil
}

// RootLog2Step is the root log2step in Dave microarchitecture cycles.
func (layout PRTLayout) RootLog2Step() uint64 {
	return layout.rootLog2Step
}

// PeriodLog2 is the log2 number of mcycles between two root samples: RootLog2Step − 20.
func (layout PRTLayout) PeriodLog2() uint64 {
	return layout.rootLog2Step - Log2MaxUarchCyclesPerMCycle
}

// BundleHeight is the log2 number of samples in one bundle. A bundle is one input
// hash collection entry: 2^24 mcycles = 2^44 uarch steps, one sample per 2^RootLog2Step steps.
func (layout PRTLayout) BundleHeight() uint64 {
	return log2UarchCyclesPerStateHashEntry - layout.RootLog2Step()
}

// RootHeight is the binary Merkle height of the Dave root tournament.
func (layout PRTLayout) RootHeight() uint64 {
	return Log2MaxAdvanceStatesPerEpoch + Log2InputHashCollectionCapacity + layout.BundleHeight()
}

// TournamentLevelGeometry returns the log2step and height for a level in the checked table.
func (layout PRTLayout) TournamentLevelGeometry(level uint64) (log2step, height uint64, err error) {
	if layout.rootLog2Step == 0 {
		return 0, 0, fmt.Errorf("PRT layout is unset")
	}
	switch level {
	case 0:
		return layout.RootLog2Step(), layout.RootHeight(), nil
	case 1:
		return 0, layout.RootLog2Step(), nil
	default:
		return 0, 0, fmt.Errorf("tournament level %d is outside %d levels", level, TournamentLevelCount)
	}
}

func (layout PRTLayout) MatchesTournamentLevel(level, log2step, height uint64) bool {
	step, expectedHeight, err := layout.TournamentLevelGeometry(level)
	return err == nil && step == log2step && expectedHeight == height
}
