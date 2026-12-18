package queue

const (
	// EarliestDuePickInterval sets the scheduling cycle length (4) in ReadyHub's
	// 25/75 selection policy: 1 in 4 picks selects the globally earliest-due
	// bucket, and the other 3 use weighted priority. Ensures low-priority
	// backlogs cannot starve indefinitely while keeping priority weights dominant.
	// Higher: stronger strict-priority adherence, at the cost of longer tail
	// sojourn latency for low-priority buckets under saturation.
	// Lower: faster draining of oldest work, at the cost of diluting priority
	// differentiation during bursts.
	EarliestDuePickInterval = 4

	// DefaultReadySelectorTopN is retained for configuration and API
	// compatibility (128). ReadyHub now indexes all due L4 scopes in a weight
	// Fenwick tree so weighted-priority picks sample the entire due set in
	// O(log G) without a TopN starvation cliff.
	DefaultReadySelectorTopN = 128

	// DefaultReadySelectorScopeCap caps how many ready pointers per L4 scope
	// contribute weight to ReadyHub's hierarchical weighted-priority selector (4).
	// Prevents a single L4 scope with thousands of key-queue buckets from
	// drowning out smaller scopes.
	// Higher: gives wide multi-bucket L4 scopes proportionally more dispatch
	// share, at the cost of unfairness toward single-bucket functions.
	// Lower: stricter per-scope fairness (1 = pure per-scope weight), at the cost
	// of slower draining for legitimately wide multi-key functions.
	DefaultReadySelectorScopeCap = 4

	// DefaultReadySelectorL1Cap caps how many child scopes per L1 tenant
	// contribute weight to ReadyHub's top-level weighted-priority selector (1).
	// Strict 1:1 per-tenant fairness prevents a tenant with thousands of active
	// functions from outweighing a single-function tenant at equal priority.
	// Multi-tenant systems MUST populate non-zero Scope.L1 IDs on PointerKeys and
	// pair this selector cap with a bounded ReadyHubOptions.MaxEntriesPerL1 so
	// admission isolation matches dispatch fairness.
	// Higher: gives multi-env/multi-function tenants proportionally more share,
	// at the cost of noisy-neighbor skew against smaller tenants.
	// Lower (1): strict equal share per tenant weighted only by priority.
	DefaultReadySelectorL1Cap = 1

	// DefaultReadySelectorL2Cap caps how many L3 apps per L2 environment
	// contribute weight inside an L1 tenant's subtree (1). Strict 1:1 per-env
	// fairness (Path A default: L1Cap=1, L2Cap=1, L3Cap=4, L4Cap=4) prevents
	// multi-app preview/branch environments from outweighing a single-app
	// production environment within the same account.
	DefaultReadySelectorL2Cap = 1

	// DefaultReadySelectorL3Cap caps how many L4 functions per L3 app
	// contribute weight inside an L2 environment's subtree (4).
	DefaultReadySelectorL3Cap = 4

	// Default L1 (account/tenant) billing-tier priority weights (paired with
	// DefaultReadySelectorL1Cap = 1 and strict per-tier priority resolution so
	// L4/L5 overrides never escalate an account's L1 share and low-priority
	// preview/backfill work never drags an account's L1 weight down).
	//
	// Weights sum to 1000 for an exact 50% / 35% / 15% split when one account of
	// each tier competes: Enterprise (500 = 50%), Pro (350 = 35%), Free (150 = 15%).
	// Unset accounts resolve to DefaultScopePriority (100); explicitly assign
	// PriorityAccountFree (or use PriorityProfile.FreeAccountPriorityReq) when
	// exact 15% Free share is desired. Override at runtime via PriorityProfile.
	PriorityAccountFree       uint16 = 150
	PriorityAccountPro        uint16 = 350
	PriorityAccountEnterprise uint16 = 500

	// Default L2 (environment) priority weights (paired with
	// DefaultReadySelectorL2Cap = 1 so production environments receive an exact
	// 4:1 (80% / 20%) dispatch ratio over non-production (preview/branch)
	// environments within the same account without diluting L1 fairness).
	//
	// Because unset L2 scopes inherit their parent L1 weight, accounts whose L1
	// weight exceeds PriorityEnvProduction (e.g. PriorityAccountEnterprise = 500)
	// should explicitly set both Production and Preview env priorities so
	// non-prod environments do not inherit L1 and outrank Production.
	PriorityEnvProduction uint16 = 400
	PriorityEnvPreview    uint16 = 100
)

// PriorityProfile holds tunable L1 (account billing-tier) and L2 (environment)
// priority weights for multi-tenant dispatch scheduling. Any zero field falls
// back to the corresponding package default via Normalized().
type PriorityProfile struct {
	AccountFree       uint16
	AccountPro        uint16
	AccountEnterprise uint16
	EnvProduction     uint16
	EnvPreview        uint16
}

// DefaultPriorityProfile returns the default multi-tenant PriorityProfile:
// Enterprise=500 (50%), Pro=350 (35%), Free=150 (15%), and Production=400 vs
// Preview=100 (4:1 / 80%-20% within an account).
func DefaultPriorityProfile() PriorityProfile {
	return PriorityProfile{
		AccountFree:       PriorityAccountFree,
		AccountPro:        PriorityAccountPro,
		AccountEnterprise: PriorityAccountEnterprise,
		EnvProduction:     PriorityEnvProduction,
		EnvPreview:        PriorityEnvPreview,
	}
}

// Normalized returns a copy of p with any zero field replaced by the
// corresponding default from DefaultPriorityProfile().
func (p PriorityProfile) Normalized() PriorityProfile {
	def := DefaultPriorityProfile()
	if p.AccountFree == 0 {
		p.AccountFree = def.AccountFree
	}
	if p.AccountPro == 0 {
		p.AccountPro = def.AccountPro
	}
	if p.AccountEnterprise == 0 {
		p.AccountEnterprise = def.AccountEnterprise
	}
	if p.EnvProduction == 0 {
		p.EnvProduction = def.EnvProduction
	}
	if p.EnvPreview == 0 {
		p.EnvPreview = def.EnvPreview
	}
	return p
}

// AccountPriorityReq constructs an explicit L1 (account/tenant) priority
// request with the given weight.
func (p PriorityProfile) AccountPriorityReq(accountID [16]byte, priority uint16, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL1,
		ScopeID:  accountID,
		Priority: priority,
		Version:  version,
		Explicit: true,
	}
}

// FreeAccountPriorityReq constructs an explicit L1 request assigning the
// profile's AccountFree weight (default PriorityAccountFree = 150).
func (p PriorityProfile) FreeAccountPriorityReq(accountID [16]byte, version uint64) SetScopePriorityReq {
	return p.AccountPriorityReq(accountID, p.Normalized().AccountFree, version)
}

// ProAccountPriorityReq constructs an explicit L1 request assigning the
// profile's AccountPro weight (default PriorityAccountPro = 350).
func (p PriorityProfile) ProAccountPriorityReq(accountID [16]byte, version uint64) SetScopePriorityReq {
	return p.AccountPriorityReq(accountID, p.Normalized().AccountPro, version)
}

// EnterpriseAccountPriorityReq constructs an explicit L1 request assigning the
// profile's AccountEnterprise weight (default PriorityAccountEnterprise = 500).
func (p PriorityProfile) EnterpriseAccountPriorityReq(accountID [16]byte, version uint64) SetScopePriorityReq {
	return p.AccountPriorityReq(accountID, p.Normalized().AccountEnterprise, version)
}

// ProductionEnvPriorityReq constructs an explicit L2 (environment) request
// assigning the profile's EnvProduction weight (default PriorityEnvProduction = 400).
func (p PriorityProfile) ProductionEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL2,
		ScopeID:  envID,
		Priority: p.Normalized().EnvProduction,
		Version:  version,
		Explicit: true,
	}
}

// PreviewEnvPriorityReq constructs an explicit L2 (environment) request
// assigning the profile's EnvPreview weight (default PriorityEnvPreview = 100)
// for non-production (preview/branch) environments.
func (p PriorityProfile) PreviewEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return SetScopePriorityReq{
		Level:    ScopeLevelL2,
		ScopeID:  envID,
		Priority: p.Normalized().EnvPreview,
		Version:  version,
		Explicit: true,
	}
}

// SetAccountPriorityReq constructs an explicit L1 (account/tenant) priority
// request for billing-tier dispatch scheduling (e.g., PriorityAccountFree,
// PriorityAccountPro, PriorityAccountEnterprise).
func SetAccountPriorityReq(accountID [16]byte, priority uint16, version uint64) SetScopePriorityReq {
	return DefaultPriorityProfile().AccountPriorityReq(accountID, priority, version)
}

// SetProductionEnvPriorityReq constructs an explicit L2 (environment) priority
// request assigning PriorityEnvProduction (400) so production environments
// receive 4:1 (80%/20%) dispatch preference over non-production environments
// within the same account without affecting cross-account L1 fairness.
func SetProductionEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return DefaultPriorityProfile().ProductionEnvPriorityReq(envID, version)
}

// SetPreviewEnvPriorityReq constructs an explicit L2 (environment) priority
// request assigning PriorityEnvPreview (100) for non-production (preview or
// branch) environments.
func SetPreviewEnvPriorityReq(envID [16]byte, version uint64) SetScopePriorityReq {
	return DefaultPriorityProfile().PreviewEnvPriorityReq(envID, version)
}
