package driver_test

import (
	"reflect"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/elfpatch"
)

// TestComputePatchSpecHash_MatchesElfpatchPlanRows ensures driver.PlannedPatchSpecRows
// (which drives ComputePatchSpecHash cache invalidation) never drifts from
// elfpatch.PlanRows across any combination of driver major and feature toggles.
func TestComputePatchSpecHash_MatchesElfpatchPlanRows(t *testing.T) {
	majors := []int{580, 620}
	bools := []bool{false, true}

	seen := make(map[string]string)
	for _, major := range majors {
		p2pModes := []string{config.P2POff}
		if major >= 620 {
			p2pModes = []string{config.P2POff, config.P2POn, config.P2PCross}
		}
		for _, skipBinSched := range bools {
			for _, vfCfg := range bools {
				for _, needVF := range bools {
					for _, keepDisp := range bools {
						for _, liveMig := range bools {
							for _, dc := range bools {
								for _, mig := range bools {
									for _, het := range bools {
										for _, p2p := range p2pModes {
											dPlan := driver.PatchPlan{
												Major:               major,
												SkipBinaryScheduler: skipBinSched,
												VFCountCfg:          vfCfg,
												NeedVFCount:         needVF,
												KeepBootDisplay:     keepDisp,
												LiveMigration:       liveMig,
												DCUnlocks:           dc,
												BlackwellMIG:        mig,
												HetShortfall:        het,
												P2P:                 p2p,
											}
											ePlan := elfpatch.PatchPlan{
												Major:               major,
												SkipBinaryScheduler: skipBinSched,
												VFCountCfg:          vfCfg,
												NeedVFCount:         needVF,
												KeepBootDisplay:     keepDisp,
												LiveMigration:       liveMig,
												DCUnlocks:           dc,
												BlackwellMIG:        mig,
												HetShortfall:        het,
												P2P:                 p2p,
											}
											wantRows, err := elfpatch.PlanRows(ePlan)
											if err != nil {
												t.Fatalf("elfpatch.PlanRows(%+v) error: %v", ePlan, err)
											}
											if devices.NeedsGrCapsMajor(major) {
												wantRows = append(wantRows, "plugin-gr-caps")
											}
											gotRows := driver.PlannedPatchSpecRows(dPlan)
											if !reflect.DeepEqual(gotRows, wantRows) {
												t.Fatalf("PlannedPatchSpecRows drift for plan %+v:\ngot:  %v\nwant: %v", dPlan, gotRows, wantRows)
											}
											h := driver.ComputePatchSpecHash(dPlan)
											if len(h) != 64 {
												t.Fatalf("ComputePatchSpecHash(%+v) = %q, want 64-char sha256", dPlan, h)
											}
											seen[h] = h
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// Spot-check the 4 rows restored by BUG-063-6 are explicitly present on R620 default.
	r620Rows := driver.PlannedPatchSpecRows(driver.PatchPlan{
		Major:        620,
		DCUnlocks:    true,
		BlackwellMIG: true,
	})
	rowSet := make(map[string]bool, len(r620Rows))
	for _, r := range r620Rows {
		rowSet[r] = true
	}
	for _, must := range []string{"dc-w2-present-pace", "dc-nvenc-unlimited", "dc-cuda-p0-clocks", "mig-rollback-status"} {
		if !rowSet[must] {
			t.Fatalf("R620 PlannedPatchSpecRows missing %q (got %v)", must, r620Rows)
		}
	}
}
