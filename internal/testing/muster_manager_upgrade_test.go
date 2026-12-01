package testing

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLowerVersionIsBelowTheBinaryUnderTest(t *testing.T) {
	for underTest, want := range map[string]string{
		"v5.24.0":       "5.24.0-pre-upgrade",
		"5.24.0":        "5.24.0-pre-upgrade",
		"v5.24.0+dirty": "5.24.0-pre-upgrade",
		"v5.67.0-rc.23.0.20261128222710-f5aef8977473+dirty": "0.0.0-upgrade-from-self",
		"v5.23.6-0.20260915195350-977012d023ba":             "0.0.0-upgrade-from-self",
		"dev":                                               "0.0.0-upgrade-from-self",
		"version unknown: exit 1":                           "0.0.0-upgrade-from-self",
		"v5.24.2 (commit abc, built today)":                 "5.24.2-pre-upgrade",
		"v5.24":                                             "0.0.0-upgrade-from-self",
		"v5.x.0":                                            "0.0.0-upgrade-from-self",
		"":                                                  "0.0.0-upgrade-from-self",
		"v5..0":                                             "0.0.0-upgrade-from-self",
		"v1.2.3-rc.1":                                       "0.0.0-upgrade-from-self",
		"muster version v5.24.0 junk":                       "0.0.0-upgrade-from-self",
	} {
		require.Equal(t, want, lowerVersion(underTest), underTest)
	}
}

func TestUpgradeFromNeedsItsBinary(t *testing.T) {
	m := &musterInstanceManager{logger: NewSilentLogger(false, false)}
	previous := &MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{UpgradeFrom: UpgradeFromPrevious}}
	require.Empty(t, m.upgradeUnavailableReason(nil))
	require.Empty(t, m.upgradeUnavailableReason(&MusterPreConfiguration{InstanceEnvironment: InstanceEnvironment{UpgradeFrom: UpgradeFromSelf}}))
	require.Contains(t, m.upgradeUnavailableReason(previous), "muster test --upgrade-from <binary>")
	_, err := m.upgradeFromBinary(previous)
	require.ErrorContains(t, err, "--upgrade-from")

	m.UseUpgradeFromBinary(filepath.Join(t.TempDir(), "gone"))
	require.Empty(t, m.upgradeUnavailableReason(previous))
	_, err = m.upgradeFromBinary(previous)
	require.ErrorContains(t, err, "no such binary")

	binary := filepath.Join(t.TempDir(), "muster-previous")
	require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o700)) //nolint:gosec
	m.UseUpgradeFromBinary(binary)
	path, err := m.upgradeFromBinary(previous)
	require.NoError(t, err)
	require.Equal(t, binary, path)

	path, err = m.upgradeFromBinary(&MusterPreConfiguration{})
	require.NoError(t, err)
	require.Empty(t, path, "no upgrade_from: the binary under test")
	path, err = m.upgradeFromBinary(nil)
	require.NoError(t, err)
	require.Empty(t, path)
}

func TestBuildMusterBinaryReportsTheCompiler(t *testing.T) {
	err := buildMusterBinary(t.TempDir(), filepath.Join(t.TempDir(), "out"), "-X x=y")
	require.ErrorContains(t, err, "go build in")
}

func TestFindMusterCheckoutFromAPackageDirectory(t *testing.T) {
	dir, err := findMusterCheckout()
	require.NoError(t, err, "the tests run inside the checkout")
	require.True(t, isInMusterSource(dir))
}

func TestUpgradeInstanceNeedsAnUpgradeFrom(t *testing.T) {
	m := &musterInstanceManager{logger: NewSilentLogger(false, false)}
	inst := replicatedInstance()
	inst.ServeBinaryPath = "/old"
	_, err := m.UpgradeInstance(context.Background(), inst, nil)
	require.ErrorContains(t, err, "replica-1 already runs the binary under test")

	bare := &TestToolsHandler{logger: NewSilentLogger(false, false)}
	_, err = bare.HandleTestTool(context.Background(), TestToolUpgradeInstance, map[string]interface{}{})
	require.ErrorContains(t, err, "not available")
	require.True(t, IsTestTool(TestToolUpgradeInstance))
}

func TestRunningScenarioMayUpgradeFromSelf(t *testing.T) {
	content := "name: x\ncategory: behavioral\nconcept: workflow\npre_configuration:\n  upgrade_from: self\n" +
		"steps:\n  - id: s\n    tool: test_upgrade_instance\n    expected: {success: true}\n"
	scenario, err := loadScenarioText(t, content)
	require.NoError(t, err)
	require.Equal(t, UpgradeFromSelf, scenario.PreConfiguration.UpgradeFrom)
}
