package testing

import (
	"fmt"
	"time"
)

// DurableEnvironment is the part of a pre-configuration that durable runs
// need: a Postgres database, several replicas of the instance, organizations
// with their namespaces, Kubernetes objects applied before the start, a
// frozen clock and an upgrade. Scenarios written ahead of the features they
// specify (pending: ...) use these keys; a scenario that runs may use only
// those whose harness side exists (see validateDurableEnvironment).
type DurableEnvironment struct {
	// Postgres gives the scenario a database of its own on the run's
	// Postgres server, whose DSN muster serve gets in MUSTER_POSTGRES_DSN; a
	// run without Postgres skips the scenario.
	Postgres bool `yaml:"postgres,omitempty"`
	// Replicas is the number of muster serve processes the instance runs
	// against the same API server and Postgres database; 1 when unset.
	Replicas int `yaml:"replicas,omitempty"`
	// Organizations are the organizations the scenario acts in, each with a
	// namespace and a principal muster acts as.
	Organizations []OrganizationConfig `yaml:"organizations,omitempty"`
	// Resources are Kubernetes objects applied, in order, before muster
	// serve starts.
	Resources []ResourceConfig `yaml:"resources,omitempty"`
	// Clock configures the scenario's injected clock.
	Clock *ClockConfig `yaml:"clock,omitempty"`
	// UpgradeFrom is the binary the instance starts on, for a scenario that
	// upgrades it with test_upgrade_instance: UpgradeFromSelf or
	// UpgradeFromPrevious.
	UpgradeFrom string `yaml:"upgrade_from,omitempty"`

	// Components are the programs that run for real next to muster serve
	// (Beekeeper, pro and devctl), by name. Their shape is open until the
	// harness runs them: pending scenarios may use any.
	Components map[string]interface{} `yaml:"components,omitempty"`
	// FakeGitHub is the fake GitHub API pro and devctl read and write:
	// installations, repositories, the board. Open until built.
	FakeGitHub map[string]interface{} `yaml:"fake_github,omitempty"`
	// FakeRunners are fake runners that speak Beekeeper's runner API. Open
	// until built.
	FakeRunners []map[string]interface{} `yaml:"fake_runners,omitempty"`
}

// OrganizationConfig is one organization of a scenario.
type OrganizationConfig struct {
	// Name is the organization's name; its namespace is org-<name>.
	Name string `yaml:"name"`
	// ClientID is the Dex client the organization's principal signs in as;
	// <name>-principal when unset.
	ClientID string `yaml:"client_id,omitempty"`
	// Toolset is the principal's toolset as inline selectors
	// ("tool:<name>", "preset:<name>", ...); ["preset:full"] when unset.
	Toolset []string `yaml:"toolset,omitempty"`
}

// ResourceConfig is one Kubernetes object a scenario applies before muster
// serve starts.
type ResourceConfig struct {
	// Namespace is the namespace the object is applied to; the instance's
	// namespace when unset and the object is namespaced.
	Namespace string `yaml:"namespace,omitempty"`
	// Manifest is the object, as it would be written to a file.
	Manifest map[string]interface{} `yaml:"manifest"`
}

// ClockConfig configures a scenario's injected clock.
type ClockConfig struct {
	// Start freezes the clock at this instant in every replica, mock and
	// restart: it then moves only by test_advance_clock, so every time muster
	// stores is exact.
	Start time.Time `yaml:"start,omitempty"`
}

const (
	// UpgradeFromSelf starts the instance on the build under test, reporting
	// a lower version: the rollout the first release with a feature must
	// survive.
	UpgradeFromSelf = "self"
	// UpgradeFromPrevious starts the instance on the binary muster test
	// --upgrade-from names, the previous release.
	UpgradeFromPrevious = "previous"
)

// durableFeature is a key of the durable-runs environment and the slice that
// gives it a harness side; a running scenario that uses one whose slice has
// not landed fails validation instead of running without it.
type durableFeature struct {
	key   string
	slice string
	used  func(*MusterPreConfiguration) bool
}

// sliceScenarioRunner is the slice that gives the durable-runs environment
// its harness side.
const sliceScenarioRunner = "giantswarm/muster#1933"

// durableFeaturesNotImplemented lists the keys that only pending scenarios
// may use for now.
var durableFeaturesNotImplemented = []durableFeature{
	{"pre_configuration.components", sliceScenarioRunner, func(p *MusterPreConfiguration) bool { return len(p.Components) > 0 }},
	{"pre_configuration.fake_github", sliceScenarioRunner, func(p *MusterPreConfiguration) bool { return len(p.FakeGitHub) > 0 }},
	{"pre_configuration.fake_runners", sliceScenarioRunner, func(p *MusterPreConfiguration) bool { return len(p.FakeRunners) > 0 }},
}

// validateDurableEnvironment checks the durable-runs keys of a scenario: their
// values always, and for a scenario that runs, that the harness can provide
// them.
func validateDurableEnvironment(scenario TestScenario) error {
	pre := scenario.PreConfiguration
	if pre != nil {
		if pre.Replicas < 0 {
			return fmt.Errorf("pre_configuration.replicas must be positive, got %d", pre.Replicas)
		}
		if pre.Replicas > 1 && instanceMode(pre) != ModeKubernetes {
			return fmt.Errorf("pre_configuration.replicas needs mode: %s: the replicas share the instance's namespace and elect their leader on a Lease", ModeKubernetes)
		}
		switch pre.UpgradeFrom {
		case "", UpgradeFromSelf, UpgradeFromPrevious:
		default:
			return fmt.Errorf("pre_configuration.upgrade_from must be %q or %q, got %q", UpgradeFromSelf, UpgradeFromPrevious, pre.UpgradeFrom)
		}
		for i, org := range pre.Organizations {
			if org.Name == "" {
				return fmt.Errorf("pre_configuration.organizations[%d] needs a name", i)
			}
		}
		for i, res := range pre.Resources {
			if len(res.Manifest) == 0 {
				return fmt.Errorf("pre_configuration.resources[%d] needs a manifest", i)
			}
		}
		if pre.Clock != nil && pre.Clock.Start.IsZero() {
			return fmt.Errorf("pre_configuration.clock needs a start (an RFC 3339 instant)")
		}
	}
	if scenario.Pending != "" {
		return nil
	}
	if pre != nil {
		if err := validateOrganizations(pre); err != nil {
			return err
		}
		if len(pre.Resources) > 0 && instanceMode(pre) != ModeKubernetes {
			return fmt.Errorf("pre_configuration.resources needs mode: %s: they are applied to the instance's API server", ModeKubernetes)
		}
		for _, f := range durableFeaturesNotImplemented {
			if f.used(pre) {
				return fmt.Errorf("%s is not implemented yet (%s): mark the scenario pending until it is", f.key, f.slice)
			}
		}
	}
	for i, step := range append(append([]TestStep{}, scenario.Steps...), scenario.Cleanup...) {
		if err := validateStepReplica(step, instanceReplicaCount(pre)); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, step.ID, err)
		}
		if err := validateStepPrincipal(step, pre); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, step.ID, err)
		}
	}
	return nil
}

// validateStepReplica checks a step's replica against the replicas the
// instance runs. It routes the step's call to muster; a test tool that acts
// on one replica takes it as its own replica argument instead.
func validateStepReplica(step TestStep, replicas int) error {
	if step.Replica == nil {
		return nil
	}
	index := *step.Replica
	if index < 0 || index >= replicas {
		return fmt.Errorf("replica %d is out of range: the instance runs %d (pre_configuration.replicas)", index, replicas)
	}
	if IsTestTool(step.Tool) && step.Tool != TestToolCallMetaTool {
		if step.Tool != TestToolGetCR && step.Tool != TestToolScrapeMetrics {
			return fmt.Errorf("%s does not support step replica: give it args.replica where it acts on one replica", step.Tool)
		}
		if _, ok := step.Args["replica"]; ok {
			return fmt.Errorf("%s: set replica only once, on the step or in args", step.Tool)
		}
	}
	return nil
}

// validateOrganizations checks the organizations of a running scenario:
// Kubernetes mode, which gives each its namespace; names unique; and every
// mcp_servers[].namespace naming one of them.
func validateOrganizations(pre *MusterPreConfiguration) error {
	if len(pre.Organizations) > 0 && instanceMode(pre) != ModeKubernetes {
		return fmt.Errorf("pre_configuration.organizations needs mode: %s: each organization is a namespace", ModeKubernetes)
	}
	seen := map[string]bool{}
	for _, org := range pre.Organizations {
		if seen[org.Name] {
			return fmt.Errorf("pre_configuration.organizations names %q twice", org.Name)
		}
		seen[org.Name] = true
	}
	for _, server := range pre.MCPServers {
		if server.Namespace != "" && !seen[server.Namespace] {
			return fmt.Errorf("mcp server %q: namespace %q names no organization of pre_configuration.organizations", server.Name, server.Namespace)
		}
	}
	return nil
}

// validateStepPrincipal checks a step's as_principal: an organization of the
// scenario, on a call to muster, not combined with as_user.
func validateStepPrincipal(step TestStep, pre *MusterPreConfiguration) error {
	if step.AsPrincipal == "" {
		return nil
	}
	if _, ok := findOrganization(pre, step.AsPrincipal); !ok {
		return fmt.Errorf("as_principal %q names no organization of pre_configuration.organizations", step.AsPrincipal)
	}
	if IsTestTool(step.Tool) && step.Tool != TestToolCallMetaTool {
		return fmt.Errorf("as_principal calls muster as the principal; %s is a test tool", step.Tool)
	}
	if step.AsUser != "" {
		return fmt.Errorf("as_principal and as_user both name the caller: set one")
	}
	return nil
}
