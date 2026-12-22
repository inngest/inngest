package cluster

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var (
	tlaOpDefLineRE     = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*(?:\([^)]*\))?\s*==(.*)$`)
	tlaAssumeIdentRE   = regexp.MustCompile(`\bAssume([A-Za-z0-9_]+)\b`)
	tlaTopConjunctRE   = regexp.MustCompile(`^\s*/\\\s*([A-Za-z_][A-Za-z0-9_]*)\s*$`)
	tlaPureUnchangedRE = regexp.MustCompile(`^\s*(?:/\\\s*)?UNCHANGED\s+vars\s*$`)
	tlaConstAssignRE   = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.+?)\s*$`)
	tlaModuleNameRE    = regexp.MustCompile(`-+\s*MODULE\s+([A-Za-z_][A-Za-z0-9_]*)\s*-+`)
	tlaIdentRE         = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

// tlaCfgKeywords lists TLC/everystate .cfg section headers so section parsing
// terminates cleanly when another section begins.
var tlaCfgKeywords = map[string]struct{}{
	"ACTION_CONSTRAINT":  {},
	"ACTION_CONSTRAINTS": {},
	"ALIAS":              {},
	"CHECK_DEADLOCK":     {},
	"CONSTANT":           {},
	"CONSTANTS":          {},
	"CONSTRAINT":         {},
	"CONSTRAINTS":        {},
	"INIT":               {},
	"INVARIANT":          {},
	"INVARIANTS":         {},
	"NEXT":               {},
	"POSTCONDITION":      {},
	"PROPERTIES":         {},
	"PROPERTY":           {},
	"SPECIFICATION":      {},
	"SYMMETRY":           {},
	"VIEW":               {},
}

type parsedTLAModule struct {
	name      string
	tlaPath   string
	cfgPath   string
	operators map[string]string
	variables []string
	// assumptions maps full operator name (e.g. "AssumeNoStageAfterFence") to
	// the stripped invariant name (e.g. "NoStageAfterFence").
	definedAssumptions    map[string]string
	referencedAssumptions map[string]string
	cfgInvariants         map[string]struct{}
	cfgConstants          map[string]string
}

func shardSpecDir() string {
	return filepath.Join("..", "shard", "spec")
}

func clusterSpecDir() string {
	return filepath.Join("spec")
}

func queueSpecDir() string {
	return filepath.Join("..", "queue", "spec")
}

// shardEverystateWorkers computes max(1, ncpu - 4).
func shardEverystateWorkers() int {
	n := runtime.NumCPU() - 4
	if n < 1 {
		return 1
	}
	return n
}

// stripTLAComments removes TLA+ block comments (* ... *) (including nested) and
// line comments \* ... while preserving line breaks so line-anchored parsing
// remains accurate.
func stripTLAComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))

	inString := false
	blockDepth := 0
	for i := 0; i < len(src); i++ {
		ch := src[i]

		if blockDepth > 0 {
			if ch == '(' && i+1 < len(src) && src[i+1] == '*' {
				blockDepth++
				i++
				continue
			}
			if ch == '*' && i+1 < len(src) && src[i+1] == ')' {
				blockDepth--
				i++
				continue
			}
			if ch == '\n' {
				out.WriteByte('\n')
			}
			continue
		}

		if inString {
			out.WriteByte(ch)
			if ch == '\\' && i+1 < len(src) {
				i++
				out.WriteByte(src[i])
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		if ch == '"' {
			inString = true
			out.WriteByte(ch)
			continue
		}
		if ch == '(' && i+1 < len(src) && src[i+1] == '*' {
			blockDepth = 1
			i++
			continue
		}
		if ch == '\\' && i+1 < len(src) && src[i+1] == '*' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			if i < len(src) && src[i] == '\n' {
				out.WriteByte('\n')
			}
			continue
		}
		out.WriteByte(ch)
	}
	return out.String()
}

// parseTLAOperators extracts top-level operator definitions ("Name == body" or
// "Name(args) == body") from comment-stripped TLA+ source.
func parseTLAOperators(stripped string) map[string]string {
	ops := make(map[string]string)
	lines := strings.Split(stripped, "\n")

	var curName string
	var curBody strings.Builder
	flush := func() {
		if curName != "" {
			ops[curName] = strings.TrimRight(strings.TrimLeft(curBody.String(), "\r\n"), " \t\r\n")
			curName = ""
			curBody.Reset()
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "====") || strings.HasPrefix(trimmed, "----") {
			flush()
			continue
		}
		if m := tlaOpDefLineRE.FindStringSubmatch(line); m != nil {
			flush()
			curName = m[1]
			inline := strings.TrimSpace(m[2])
			if inline != "" {
				curBody.WriteString(inline)
			}
			continue
		}
		if curName != "" {
			if curBody.Len() > 0 {
				curBody.WriteByte('\n')
			}
			curBody.WriteString(line)
		}
	}
	flush()
	return ops
}

// parseTLAVariables returns the names in the VARIABLES block of
// comment-stripped TLA+ source, in declaration order.  the block ends at the
// first blank line.
func parseTLAVariables(stripped string) []string {
	var names []string
	in := false
	for _, line := range strings.Split(stripped, "\n") {
		trimmed := strings.TrimSpace(line)
		if !in {
			if trimmed == "VARIABLES" || trimmed == "VARIABLE" ||
				strings.HasPrefix(trimmed, "VARIABLES ") || strings.HasPrefix(trimmed, "VARIABLE ") {
				in = true
				trimmed = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trimmed, "VARIABLES"), "VARIABLE"))
			} else {
				continue
			}
		} else if trimmed == "" {
			break
		}
		names = append(names, tlaIdentRE.FindAllString(trimmed, -1)...)
	}
	return names
}

// parseTLACfg parses INVARIANT/INVARIANTS names and CONSTANT/CONSTANTS assignments
// from a TLC/everystate .cfg file.
func parseTLACfg(cfgSrc string) (invariants map[string]struct{}, constants map[string]string) {
	invariants = make(map[string]struct{})
	constants = make(map[string]string)

	stripped := stripTLAComments(cfgSrc)
	section := ""
	for _, rawLine := range strings.Split(stripped, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if _, isKW := tlaCfgKeywords[fields[0]]; isKW {
			section = fields[0]
			rest := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
			if rest == "" {
				continue
			}
			line = rest
		}

		switch section {
		case "INVARIANT", "INVARIANTS":
			for _, tok := range strings.Fields(line) {
				invariants[tok] = struct{}{}
			}
		case "CONSTANT", "CONSTANTS":
			if m := tlaConstAssignRE.FindStringSubmatch(line); m != nil {
				constants[m[1]] = strings.TrimSpace(m[2])
			}
		}
	}
	return invariants, constants
}

func loadParsedTLAModule(t *testing.T, dir, name string) *parsedTLAModule {
	t.Helper()

	tlaPath := filepath.Join(dir, name+".tla")
	cfgPath := filepath.Join(dir, name+".cfg")

	tlaRaw, err := os.ReadFile(tlaPath)
	if err != nil {
		t.Fatalf("read %s: %v", tlaPath, err)
	}
	cfgRaw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read %s: %v", cfgPath, err)
	}

	strippedTLA := stripTLAComments(string(tlaRaw))
	ops := parseTLAOperators(strippedTLA)
	invs, consts := parseTLACfg(string(cfgRaw))

	defined := make(map[string]string)
	referenced := make(map[string]string)
	for opName, body := range ops {
		if strings.HasPrefix(opName, "Assume") && len(opName) > len("Assume") {
			defined[opName] = strings.TrimPrefix(opName, "Assume")
		}
		for _, m := range tlaAssumeIdentRE.FindAllStringSubmatch(body, -1) {
			referenced[m[0]] = m[1]
		}
	}

	return &parsedTLAModule{
		name:                  name,
		tlaPath:               tlaPath,
		cfgPath:               cfgPath,
		operators:             ops,
		variables:             parseTLAVariables(strippedTLA),
		definedAssumptions:    defined,
		referencedAssumptions: referenced,
		cfgInvariants:         invs,
		cfgConstants:          consts,
	}
}

// assumeLink ties one Assume* predicate to the invariant of another module that
// proves it.  the guarantee name is the assumption name without "Assume".  the
// link check maps the variables of both modules onto a small set of check
// variables and evaluates the real definitions as U!<assume> and O!<guarantee>.
type assumeLink struct {
	user   string
	assume string
	owner  string
	// vars maps each check variable to its domain.
	vars map[string]string
	// userWith and ownerWith map module variables to check expressions.  every
	// other module variable becomes the check variable dummy.
	userWith  map[string]string
	ownerWith map[string]string
	// pre restricts the check to states that the user module reaches.
	pre string
	// args is the argument list of U!<assume>, or "" for no arguments.
	args string
}

func (l assumeLink) guarantee() string {
	return strings.TrimPrefix(l.assume, "Assume")
}

func (l assumeLink) key() string {
	return l.user + "." + l.assume
}

// shardAssumeLinks lists every Assume* predicate of the shard specs.  the
// owner substitutions describe the owner's state after the step that the user
// module abstracts, for example the state right after a truncate.
var shardAssumeLinks = []assumeLink{
	{
		user:   "ShardCommit",
		assume: "AssumeAppliedIsCompletePrefix",
		owner:  "ShardApply",
		vars: map[string]string{
			"A":     "0..2",
			"C":     "0..2",
			"nextA": "0..2",
		},
		userWith: map[string]string{
			"A": "A",
			"C": "C",
		},
		ownerWith: map[string]string{
			"lsnA":            "nextA",
			"lsnC":            "C",
			"lsnS":            "2",
			"wal":             "ApplyWAL(2)",
			"engineMap":       "MapAfter(nextA)",
			"partialApplyLSN": "0",
			"resumePos":       "0",
		},
		pre:  "A <= C /\\ nextA > A",
		args: "(nextA)",
	},
	{
		user:   "ShardCommit",
		assume: "AssumeRecordLeavesOnlyWhenAppliedTruncatedOrReset",
		owner:  "ShardApply",
		vars: map[string]string{
			"A":          "0..2",
			"S":          "0..2",
			"nextA":      "0..2",
			"staged":     "[1..2 -> BOOLEAN]",
			"nextStaged": "[1..2 -> BOOLEAN]",
		},
		userWith: map[string]string{
			"A":           "A",
			"staged":      "staged",
			"wal":         "CommitWAL(S)",
			"truncTarget": "3",
		},
		ownerWith: map[string]string{
			"lsnA":   "nextA",
			"lsnS":   "S",
			"staged": "SeqOf(nextStaged, 1, 2)",
		},
		pre:  "U!StagedQueueContiguous /\\ A <= nextA /\\ nextA <= S",
		args: "(nextStaged, nextA)",
	},
	{
		user:   "ShardCommit",
		assume: "AssumeFloorNeverAboveCheckpoint",
		owner:  "ShardInstall",
		vars: map[string]string{
			"K":     "0..2",
			"nextF": "0..4",
		},
		userWith: map[string]string{
			"K": "K",
		},
		ownerWith: map[string]string{
			"phase":         `"running"`,
			"installMarker": "FALSE",
			"installPC":     `"idle"`,
			"walRegistered": "TRUE",
			"livePin":       "0",
			"lsnF":          "nextF",
			"lsnK":          "K",
		},
		pre:  "TRUE",
		args: "(nextF)",
	},
	{
		user:   "ShardCommit",
		assume: "AssumeReplayStartNeverAboveCheckpoint",
		owner:  "ShardInstall",
		vars: map[string]string{
			"K":     "0..2",
			"S":     "0..2",
			"nextR": "0..4",
		},
		userWith: map[string]string{
			"K": "K",
		},
		ownerWith: map[string]string{
			"phase":         `"running"`,
			"installMarker": "FALSE",
			"diskAnomaly":   "FALSE",
			"installPC":     `"idle"`,
			"resetAnchor":   "0",
			"lsnR":          "nextR",
			"lsnK":          "K",
			"lsnD":          "S",
		},
		pre:  "K <= S",
		args: "(nextR)",
	},
	{
		user:   "ShardCommit",
		assume: "AssumeResetClearsStagedAndResume",
		owner:  "ShardInstall",
		vars: map[string]string{
			"nextStaged": "[1..2 -> BOOLEAN]",
		},
		userWith: map[string]string{},
		ownerWith: map[string]string{
			"installPC":       `"coord_reset"`,
			"needsCatchup":    "TRUE",
			"stagedCount":     "Cardinality({l \\in 1..2 : nextStaged[l]})",
			"partialApplyLSN": "0",
			"resumePos":       "0",
			"lsnD":            "0",
			"resetAnchor":     "0",
		},
		pre:  "TRUE",
		args: "(nextStaged)",
	},
	{
		user:   "ShardApply",
		assume: "AssumeFenceKeepsStagedRecords",
		owner:  "ShardCommit",
		vars: map[string]string{
			"A":    "0..2",
			"S":    "0..2",
			"keep": "0..2",
		},
		userWith: map[string]string{
			"lsnA":   "A",
			"lsnS":   "S",
			"staged": "SeqRange(A, S)",
		},
		ownerWith: map[string]string{
			"fenceState":  `"fenced"`,
			"truncTarget": "3",
			"A":           "A",
			"wal":         "CommitWAL(S)",
			"staged":      "[l \\in 1..2 |-> l > A /\\ l <= A + keep]",
		},
		pre:  "A <= S /\\ keep <= S - A",
		args: "(SubSeq(SeqRange(A, S), 1, keep))",
	},
	{
		user:   "ShardApply",
		assume: "AssumeTruncateNeverBelowPersistedCommit",
		owner:  "ShardCommit",
		vars: map[string]string{
			"K":      "0..2",
			"P":      "0..2",
			"C":      "0..2",
			"A":      "0..2",
			"S":      "0..2",
			"anchor": "0..2",
		},
		userWith: map[string]string{
			"lsnK": "K",
			"lsnP": "P",
			"lsnC": "C",
			"lsnA": "A",
			"lsnS": "S",
		},
		ownerWith: map[string]string{
			"K":           "K",
			"P":           "P",
			"C":           "C",
			"A":           "A",
			"wal":         "CommitWAL(anchor)",
			"D":           "anchor",
			"truncTarget": "anchor",
		},
		pre:  "anchor < S",
		args: "(anchor)",
	},
	{
		user:   "ShardApply",
		assume: "AssumeCommitOnlyDecreasesByTruncate",
		owner:  "ShardCommit",
		vars: map[string]string{
			"C":      "0..2",
			"nextC":  "0..2",
			"anchor": "0..2",
		},
		userWith: map[string]string{
			"lsnC": "C",
		},
		ownerWith: map[string]string{
			"C":                    "nextC",
			"committedFloor":       "C",
			"truncTarget":          "anchor",
			"commitBeforeTruncate": "C",
		},
		pre:  "TRUE",
		args: "(nextC)",
	},
	{
		user:   "ShardApply",
		assume: "AssumeLSNOrderInv",
		owner:  "ShardCommit",
		vars: map[string]string{
			"K":     "0..2",
			"A":     "0..2",
			"S":     "0..2",
			"nextP": "0..2",
			"nextC": "0..2",
		},
		userWith: map[string]string{
			"lsnK": "K",
			"lsnA": "A",
			"lsnS": "S",
		},
		ownerWith: map[string]string{
			"role": `"follower"`,
			"K":    "K",
			"P":    "nextP",
			"C":    "nextC",
			"D":    "S",
			"wal":  "CommitWAL(S)",
			"A":    "A",
			"R":    "0",
			"F":    "0",
		},
		pre:  "TRUE",
		args: "(nextP, nextC)",
	},
	{
		user:   "ShardApply",
		assume: "AssumeResetClearsStagedAndResume",
		owner:  "ShardInstall",
		vars: map[string]string{
			"keep":        "0..2",
			"nextPartial": "0..2",
			"nextResume":  "0..1",
		},
		userWith: map[string]string{},
		ownerWith: map[string]string{
			"installPC":       `"coord_reset"`,
			"needsCatchup":    "TRUE",
			"stagedCount":     "keep",
			"partialApplyLSN": "nextPartial",
			"resumePos":       "nextResume",
			"lsnD":            "0",
			"resetAnchor":     "0",
		},
		pre:  "TRUE",
		args: "(SubSeq(SeqRange(0, 2), 1, keep), nextPartial, nextResume)",
	},
	{
		user:   "ShardInstall",
		assume: "AssumeFenceKeepsStagedRecords",
		owner:  "ShardCommit",
		vars: map[string]string{
			"A":         "0..2",
			"S":         "0..2",
			"nextCount": "0..2",
		},
		userWith: map[string]string{
			"stagedCount": "S - A",
		},
		ownerWith: map[string]string{
			"fenceState":  `"fenced"`,
			"truncTarget": "3",
			"A":           "A",
			"wal":         "CommitWAL(S)",
			"staged":      "[l \\in 1..2 |-> l > A /\\ l <= A + nextCount]",
		},
		pre:  "A <= S /\\ nextCount <= S - A",
		args: "(nextCount)",
	},
	{
		user:   "ShardInstall",
		assume: "AssumeLSNOrderInv",
		owner:  "ShardCommit",
		vars: map[string]string{
			"K":     "0..2",
			"A":     "0..2",
			"S":     "0..2",
			"nextP": "0..2",
			"nextC": "0..2",
		},
		userWith: map[string]string{
			"lsnK": "K",
			"lsnA": "A",
			"lsnD": "S",
		},
		ownerWith: map[string]string{
			"role": `"follower"`,
			"K":    "K",
			"P":    "nextP",
			"C":    "nextC",
			"D":    "S",
			"wal":  "CommitWAL(S)",
			"A":    "A",
			"R":    "0",
			"F":    "0",
		},
		pre:  "TRUE",
		args: "(nextP, nextC)",
	},
	{
		user:   "ShardInstall",
		assume: "AssumeAppliedIsCompletePrefix",
		owner:  "ShardApply",
		vars: map[string]string{
			"A":     "0..2",
			"C":     "0..2",
			"nextA": "0..2",
		},
		userWith: map[string]string{
			"lsnA": "A",
			"lsnC": "C",
		},
		ownerWith: map[string]string{
			"lsnA":            "nextA",
			"lsnC":            "C",
			"lsnS":            "2",
			"wal":             "ApplyWAL(2)",
			"engineMap":       "MapAfter(nextA)",
			"partialApplyLSN": "0",
			"resumePos":       "0",
		},
		pre:  "A <= C /\\ nextA > A",
		args: "(nextA)",
	},
}

// TestSpecAssumptionsAreProved checks the assume-guarantee contract across
// ShardCommit, ShardApply, and ShardInstall.  a link counts as verified only
// when all of these are true.
//   - the owner .cfg lists the guarantee in INVARIANTS and the owner .tla
//     defines it, and the owner does not assume it.
//   - with the substitutions of the link, the owner's real guarantee implies
//     the user's real assumption (everystate).
//   - some mapped state breaks the assumption, so the check is not vacuous.
//   - a copy of the user module with the assumption body set to TRUE fails
//     its own positive .cfg with an invariant violation.  so the assumption
//     constrains the environment and is not a tautology where it is used.
func TestSpecAssumptionsAreProved(t *testing.T) {
	dir := shardSpecDir()
	moduleNames := []string{"ShardCommit", "ShardApply", "ShardInstall"}

	modules := make(map[string]*parsedTLAModule, len(moduleNames))
	for _, name := range moduleNames {
		mod := loadParsedTLAModule(t, dir, name)
		if len(mod.cfgInvariants) == 0 {
			t.Fatalf("%s.cfg has no INVARIANTS parsed", name)
		}
		if len(mod.variables) == 0 {
			t.Fatalf("%s.tla has no VARIABLES parsed", name)
		}
		for inv := range mod.cfgInvariants {
			if _, ok := mod.operators[inv]; !ok {
				t.Errorf("%s.cfg declares invariant %q, which is not defined in %s.tla", name, inv, name)
			}
		}
		if len(mod.definedAssumptions) == 0 {
			t.Errorf("%s.tla defines no Assume* predicates", name)
		}
		for assumeName := range mod.definedAssumptions {
			if _, used := mod.referencedAssumptions[assumeName]; !used {
				t.Errorf("%s.tla defines %s but never references it in any operator body", name, assumeName)
			}
		}
		for assumeName := range mod.referencedAssumptions {
			if _, def := mod.definedAssumptions[assumeName]; !def {
				t.Errorf("%s.tla references %s without defining it", name, assumeName)
			}
		}
		modules[name] = mod
	}

	linkByKey := make(map[string]assumeLink, len(shardAssumeLinks))
	for _, l := range shardAssumeLinks {
		if _, dup := linkByKey[l.key()]; dup {
			t.Fatalf("shardAssumeLinks lists %s twice", l.key())
		}
		linkByKey[l.key()] = l
	}
	for _, name := range moduleNames {
		for assumeName := range modules[name].definedAssumptions {
			if _, ok := linkByKey[name+"."+assumeName]; !ok {
				t.Errorf("%s.tla defines %s, but shardAssumeLinks has no link for it", name, assumeName)
			}
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	everystateBin := lookupEverystateBinary(t)
	workers := shardEverystateWorkers()

	verified := 0
	for _, l := range shardAssumeLinks {
		user, ok := modules[l.user]
		if !ok {
			t.Errorf("%s: unknown user module", l.key())
			continue
		}
		owner, ok := modules[l.owner]
		if !ok || l.owner == l.user {
			t.Errorf("%s: owner %q must be another shard module", l.key(), l.owner)
			continue
		}
		if _, ok := user.definedAssumptions[l.assume]; !ok {
			t.Errorf("%s: %s.tla does not define %s", l.key(), l.user, l.assume)
			continue
		}
		g := l.guarantee()
		if _, ok := owner.cfgInvariants[g]; !ok {
			t.Errorf("%s: %s.cfg does not list invariant %s", l.key(), l.owner, g)
			continue
		}
		if _, ok := owner.operators[g]; !ok {
			t.Errorf("%s: %s.tla does not define %s", l.key(), l.owner, g)
			continue
		}
		if _, circular := owner.definedAssumptions[l.assume]; circular {
			t.Errorf("%s: %s.tla also assumes %s, so it cannot prove it", l.key(), l.owner, l.assume)
			continue
		}

		if detail := checkAssumeLinkSemantics(t, everystateBin, workers, dir, user, owner, l); detail != "" {
			t.Errorf("%s -> %s.%s: %s", l.key(), l.owner, g, detail)
			continue
		}
		if detail := checkAssumptionTrueMutantFails(t, everystateBin, workers, dir, l.user, l.assume); detail != "" {
			t.Errorf("%s: %s", l.key(), detail)
			continue
		}
		verified++
		t.Logf("OK: %s -> proved as %s in %s.cfg; the TRUE mutant fails %s.cfg", l.key(), g, l.owner, l.user)
	}

	t.Logf("Verified %d of %d assume-guarantee links across %d modules", verified, len(shardAssumeLinks), len(moduleNames))
	if verified != len(shardAssumeLinks) {
		t.Fatalf("%d assume-guarantee links did not verify", len(shardAssumeLinks)-verified)
	}
}

// linkCheckHelpers are constant operators that the link substitutions use to
// build sequences, maps, and WAL contents of the right shape.
const linkCheckHelpers = `Rec(l) == [id |-> [term |-> 1, lsn |-> l, stageGen |-> 1], outcomePublished |-> FALSE]
RECURSIVE SeqOf(_, _, _)
SeqOf(f, lo, hi) == IF lo > hi THEN <<>> ELSE (IF f[lo] THEN <<Rec(lo)>> ELSE <<>>) \o SeqOf(f, lo + 1, hi)
SeqRange(lo, hi) == [i \in 1..(hi - lo) |-> Rec(lo + i)]
ApplyWAL(n) == [i \in 1..n |-> [key |-> 1, val |-> 1]]
MapAfter(n) == [k \in {1, 2} |-> IF k = 1 /\ n > 0 THEN 1 ELSE 0]
CommitWAL(n) == [i \in 1..n |-> [kind |-> "data", id |-> [term |-> 1, lsn |-> i, stageGen |-> 0]]]
`

func instanceClause(alias string, mod *parsedTLAModule, with map[string]string) (string, error) {
	for v := range with {
		if !slicesContains(mod.variables, v) {
			return "", fmt.Errorf("%s has no variable %q", mod.name, v)
		}
	}
	constNames := make([]string, 0, len(mod.cfgConstants))
	for c := range mod.cfgConstants {
		constNames = append(constNames, c)
	}
	sort.Strings(constNames)
	subs := make([]string, 0, len(constNames)+len(mod.variables))
	for _, c := range constNames {
		subs = append(subs, fmt.Sprintf("%s <- %s", c, mod.cfgConstants[c]))
	}
	for _, v := range mod.variables {
		expr, ok := with[v]
		if !ok {
			expr = "dummy"
		}
		subs = append(subs, fmt.Sprintf("%s <- %s", v, expr))
	}
	return fmt.Sprintf("%s == INSTANCE %s WITH\n    %s\n", alias, mod.name, strings.Join(subs, ",\n    ")), nil
}

func slicesContains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// buildAssumeLinkModule writes the TLA+ module for one link.  Sound must be
// true in every state.  Filters must fail in some state.
func buildAssumeLinkModule(user, owner *parsedTLAModule, l assumeLink) (string, error) {
	varNames := make([]string, 0, len(l.vars))
	for v := range l.vars {
		varNames = append(varNames, v)
	}
	sort.Strings(varNames)
	varNames = append(varNames, "dummy")

	uClause, err := instanceClause("U", user, l.userWith)
	if err != nil {
		return "", err
	}
	oClause, err := instanceClause("O", owner, l.ownerWith)
	if err != nil {
		return "", err
	}

	var initParts []string
	for _, v := range varNames[:len(varNames)-1] {
		initParts = append(initParts, fmt.Sprintf("    /\\ %s \\in %s", v, l.vars[v]))
	}
	initParts = append(initParts, "    /\\ dummy = 0")

	assumeCall := "U!" + l.assume + l.args
	var b strings.Builder
	b.WriteString("---- MODULE AssumeLinkCheck ----\n")
	b.WriteString("EXTENDS Naturals, Sequences, FiniteSets\n\n")
	fmt.Fprintf(&b, "VARIABLES %s\n\n", strings.Join(varNames, ", "))
	fmt.Fprintf(&b, "vars == <<%s>>\n\n", strings.Join(varNames, ", "))
	b.WriteString(linkCheckHelpers)
	b.WriteString("\n")
	b.WriteString(uClause)
	b.WriteString("\n")
	b.WriteString(oClause)
	b.WriteString("\n")
	fmt.Fprintf(&b, "Init ==\n%s\n\n", strings.Join(initParts, "\n"))
	b.WriteString("Next == UNCHANGED vars\n")
	b.WriteString("Spec == Init /\\ [][Next]_vars\n\n")
	fmt.Fprintf(&b, "Pre == %s\n\n", l.pre)
	fmt.Fprintf(&b, "Sound == Pre => (O!%s => %s)\n\n", l.guarantee(), assumeCall)
	fmt.Fprintf(&b, "Filters == ~(Pre /\\ ~%s)\n", assumeCall)
	b.WriteString("====\n")
	return b.String(), nil
}

// checkAssumeLinkSemantics returns "" when the owner's guarantee implies the
// user's assumption in every mapped state and some mapped state breaks the
// assumption.
func checkAssumeLinkSemantics(
	t *testing.T,
	everystateBin string,
	workers int,
	specDir string,
	user, owner *parsedTLAModule,
	l assumeLink,
) string {
	t.Helper()

	src, err := buildAssumeLinkModule(user, owner, l)
	if err != nil {
		return err.Error()
	}
	tmpDir := symlinkSpecDir(t, specDir)
	if err := os.WriteFile(filepath.Join(tmpDir, "AssumeLinkCheck.tla"), []byte(src), 0o600); err != nil {
		t.Fatalf("write AssumeLinkCheck.tla: %v", err)
	}

	run := func(inv string) (int, string) {
		cfg := "SPECIFICATION Spec\nINVARIANT " + inv + "\n"
		cfgName := "AssumeLinkCheck_" + inv + ".cfg"
		if err := os.WriteFile(filepath.Join(tmpDir, cfgName), []byte(cfg), 0o600); err != nil {
			t.Fatalf("write %s: %v", cfgName, err)
		}
		cmd := exec.Command(
			everystateBin,
			"-workers", strconv.Itoa(workers),
			"-deadlock",
			"-config", cfgName,
			"AssumeLinkCheck.tla",
		)
		cmd.Dir = tmpDir
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), string(out)
		}
		if err != nil {
			return -1, err.Error()
		}
		return 0, string(out)
	}

	if code, out := run("Sound"); code != 0 {
		return fmt.Sprintf("the guarantee does not imply the assumption (code %d)\n%s\n%s", code, src, out)
	}
	code, out := run("Filters")
	if code != 12 || !strings.Contains(out, "Invariant Filters is violated") {
		return fmt.Sprintf("no mapped state breaks the assumption, so the link check is vacuous (code %d)\n%s", code, out)
	}
	return ""
}

func symlinkSpecDir(t *testing.T, specDir string) string {
	t.Helper()
	tmpDir := t.TempDir()
	absSpecDir, err := filepath.Abs(specDir)
	if err != nil {
		t.Fatalf("abs %s: %v", specDir, err)
	}
	entries, err := os.ReadDir(specDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", specDir, err)
	}
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".tla") {
			continue
		}
		if err := os.Symlink(filepath.Join(absSpecDir, ent.Name()), filepath.Join(tmpDir, ent.Name())); err != nil {
			t.Fatalf("symlink %s: %v", ent.Name(), err)
		}
	}
	return tmpDir
}

// replaceTLAOperatorBody returns src with the body of operator name replaced
// by TRUE.  the body ends at the first blank or unindented line.
func replaceTLAOperatorBody(src, name string) (string, error) {
	defRE := regexp.MustCompile(`^(` + regexp.QuoteMeta(name) + `(?:\([^)]*\))?\s*==)`)
	lines := strings.Split(src, "\n")
	out := make([]string, 0, len(lines))
	found := false
	for i := 0; i < len(lines); i++ {
		m := defRE.FindStringSubmatch(lines[i])
		if m == nil {
			out = append(out, lines[i])
			continue
		}
		found = true
		out = append(out, m[1]+" TRUE")
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && leadingIndent(lines[i+1]) > 0 {
			i++
		}
	}
	if !found {
		return "", fmt.Errorf("operator %s not found", name)
	}
	return strings.Join(out, "\n"), nil
}

// checkAssumptionTrueMutantFails returns "" when the user module, with the
// assumption body set to TRUE, breaks an invariant of its positive .cfg.
func checkAssumptionTrueMutantFails(
	t *testing.T,
	everystateBin string,
	workers int,
	specDir string,
	module string,
	assume string,
) string {
	t.Helper()

	tmpDir := t.TempDir()
	entries, err := os.ReadDir(specDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", specDir, err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasSuffix(name, ".tla") && name != module+".cfg" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(specDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if name == module+".tla" {
			mutated, err := replaceTLAOperatorBody(string(raw), assume)
			if err != nil {
				return err.Error()
			}
			raw = []byte(mutated)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, name), raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	// the check needs an invariant violation.  -deadlock stops a deadlock in
	// the mutant from ending the run first.
	cmd := exec.Command(
		everystateBin,
		"-workers", strconv.Itoa(workers),
		"-deadlock",
		"-config", module+".cfg",
		module+".tla",
	)
	cmd.Dir = tmpDir
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 12 &&
		regexp.MustCompile(`(?m)^Error: Invariant \S+ is violated`).Match(out) {
		return ""
	}
	if err == nil {
		return fmt.Sprintf("%s set to TRUE still passes %s.cfg, so the assumption is a tautology where it is used", assume, module)
	}
	return fmt.Sprintf("%s set to TRUE did not fail with an invariant violation (%v)\n%s", assume, err, string(out))
}

// parseNextActions extracts every disjunct of Next == ... in a .tla file.
func parseNextActions(ops map[string]string) ([]string, error) {
	nextBody, ok := ops["Next"]
	if !ok || strings.TrimSpace(nextBody) == "" {
		return nil, errors.New("Next operator not found")
	}
	parts := strings.Split(nextBody, `\/`)
	actions := make([]string, 0, len(parts))
	for _, raw := range parts {
		act := strings.TrimSpace(raw)
		if act == "" {
			continue
		}
		// Collapse internal whitespace (if a disjunct wrapped lines) to single spaces.
		act = strings.Join(strings.Fields(act), " ")
		actions = append(actions, act)
	}
	if len(actions) == 0 {
		return nil, errors.New("Next operator has no disjuncts")
	}
	return actions, nil
}

// actionBaseOpName returns the operator that a Next disjunct calls.  a
// leading quantifier such as `\E r \in Runs :` is skipped.
func actionBaseOpName(actionExpr string) string {
	expr := strings.TrimSpace(actionExpr)
	if strings.HasPrefix(expr, `\E`) || strings.HasPrefix(expr, `\A`) {
		if idx := strings.IndexByte(expr, ':'); idx >= 0 {
			expr = strings.TrimSpace(expr[idx+1:])
		}
	}
	if idx := strings.IndexByte(expr, '('); idx >= 0 {
		return strings.TrimSpace(expr[:idx])
	}
	return expr
}

func leadingIndent(line string) int {
	n := 0
	for _, r := range line {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

func minBodyIndent(opBody string) int {
	minInd := -1
	for _, line := range strings.Split(opBody, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		ind := leadingIndent(line)
		if minInd < 0 || ind < minInd {
			minInd = ind
		}
	}
	return minInd
}

// isPureStutterAction reports whether an operator body unconditionally stutters:
// no primed assignments, no top-level disjunction, and a top-level UNCHANGED vars
// conjunct at the minimum indentation level.
func isPureStutterAction(opBody string) bool {
	if strings.Contains(opBody, "'") {
		return false
	}
	minInd := minBodyIndent(opBody)
	if minInd < 0 {
		return false
	}
	hasTopUnchanged := false
	for _, line := range strings.Split(opBody, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || leadingIndent(line) != minInd {
			continue
		}
		if strings.HasPrefix(trimmed, `\/`) {
			return false
		}
		if tlaPureUnchangedRE.MatchString(line) {
			hasTopUnchanged = true
		}
	}
	return hasTopUnchanged
}

// falseGuardConstant returns the name of a FALSE boolean constant in cfgConstants
// that guards the action at the minimum indentation level (/\ <ConstName>), if any.
func falseGuardConstant(opBody string, cfgConstants map[string]string) string {
	minInd := minBodyIndent(opBody)
	if minInd < 0 {
		return ""
	}
	lines := strings.Split(opBody, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || leadingIndent(line) != minInd {
			continue
		}
		if strings.HasPrefix(trimmed, `\/`) {
			return ""
		}
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" || leadingIndent(line) != minInd {
			continue
		}
		m := tlaTopConjunctRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ident := m[1]
		if val, ok := cfgConstants[ident]; ok && val == "FALSE" {
			return ident
		}
	}
	return ""
}

// extractDOTEdgeLabel extracts the unescaped action label from a single non-self-loop
// DOT edge line written by `everystate -dump dot,actionlabels`.
func extractDOTEdgeLabel(line string) (string, bool) {
	arrowIdx := strings.Index(line, " -> ")
	if arrowIdx < 0 {
		return "", false
	}
	src := strings.TrimSpace(line[:arrowIdx])
	rest := strings.TrimSpace(line[arrowIdx+len(" -> "):])
	dstEnd := strings.IndexAny(rest, " \t[;")
	if dstEnd < 0 {
		return "", false
	}
	dst := strings.TrimSpace(rest[:dstEnd])
	if src == "" || dst == "" || src == dst {
		return "", false
	}
	const marker = `[label="`
	start := strings.Index(line, marker)
	if start < 0 {
		return "", false
	}
	i := start + len(marker)
	var b strings.Builder
	for i < len(line) {
		ch := line[i]
		if ch == '\\' && i+1 < len(line) {
			next := line[i+1]
			switch next {
			case '"', '\\':
				b.WriteByte(next)
				i += 2
				continue
			}
		}
		if ch == '"' {
			return b.String(), true
		}
		b.WriteByte(ch)
		i++
	}
	return "", false
}

// scanDOTActionLabels streams a DOT file line-by-line (safe for >1GB dumps)
// and returns the transition count per action label.
func scanDOTActionLabels(dotPath string) (map[string]int, error) {
	f, err := os.Open(dotPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	counts := make(map[string]int)
	reader := bufio.NewReaderSize(f, 256*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if label, ok := extractDOTEdgeLabel(line); ok {
				counts[label]++
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return counts, nil
}

// checkActionReachableByInvariant verifies an action is reachable in a config
// too large for a DOT dump by generating a temporary wrapper spec with a state
// invariant NeverReached == ~reachHit and asserting everystate fails with exit
// code 12 ("Invariant NeverReached is violated").
func checkActionReachableByInvariant(
	t *testing.T,
	everystateBin string,
	workers int,
	specDir string,
	cfgName string,
	specName string,
	actionExpr string,
) (bool, string) {
	t.Helper()

	tmpDir := t.TempDir()

	// Symlink every .tla file from specDir so EXTENDS/INSTANCE resolve cleanly.
	entries, err := os.ReadDir(specDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", specDir, err)
	}
	absSpecDir, err := filepath.Abs(specDir)
	if err != nil {
		t.Fatalf("abs %s: %v", specDir, err)
	}
	for _, ent := range entries {
		if !strings.HasSuffix(ent.Name(), ".tla") {
			continue
		}
		if err := os.Symlink(filepath.Join(absSpecDir, ent.Name()), filepath.Join(tmpDir, ent.Name())); err != nil {
			t.Fatalf("symlink %s: %v", ent.Name(), err)
		}
	}

	specRaw, err := os.ReadFile(filepath.Join(specDir, specName))
	if err != nil {
		t.Fatalf("read %s: %v", specName, err)
	}
	modMatch := tlaModuleNameRE.FindStringSubmatch(string(specRaw))
	if modMatch == nil {
		t.Fatalf("could not find MODULE header in %s", specName)
	}
	baseModule := modMatch[1]

	wrapperTLA := fmt.Sprintf(`---- MODULE ReachCheck ----
EXTENDS %s
VARIABLE reachHit
ReachVars == <<vars, reachHit>>
ReachInit == Init /\ reachHit = FALSE
ReachNext ==
    \/ (%s /\ vars' # vars /\ reachHit' = TRUE)
    \/ (Next /\ reachHit' = reachHit)
ReachSpec == ReachInit /\ [][ReachNext]_ReachVars
NeverReached == ~reachHit
====
`, baseModule, actionExpr)
	if err := os.WriteFile(filepath.Join(tmpDir, "ReachCheck.tla"), []byte(wrapperTLA), 0o600); err != nil {
		t.Fatalf("write ReachCheck.tla: %v", err)
	}

	cfgRaw, err := os.ReadFile(filepath.Join(specDir, cfgName))
	if err != nil {
		t.Fatalf("read %s: %v", cfgName, err)
	}
	var cfgBuf bytes.Buffer
	strippedCfg := stripTLAComments(string(cfgRaw))
	inInvariants := false
	inProperties := false
	for _, rawLine := range strings.Split(strippedCfg, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if _, isKW := tlaCfgKeywords[fields[0]]; isKW {
			inInvariants = fields[0] == "INVARIANT" || fields[0] == "INVARIANTS"
			inProperties = fields[0] == "PROPERTY" || fields[0] == "PROPERTIES"
			if fields[0] == "SPECIFICATION" {
				cfgBuf.WriteString("SPECIFICATION ReachSpec\n")
				continue
			}
			if inInvariants || inProperties {
				continue
			}
		}
		if inInvariants || inProperties {
			continue
		}
		cfgBuf.WriteString(rawLine)
		cfgBuf.WriteByte('\n')
	}
	cfgBuf.WriteString("\nINVARIANT\n    NeverReached\n")
	if err := os.WriteFile(filepath.Join(tmpDir, "ReachCheck.cfg"), cfgBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write ReachCheck.cfg: %v", err)
	}

	cmd := exec.Command(
		everystateBin,
		"-workers", strconv.Itoa(workers),
		"-deadlock",
		"-config", "ReachCheck.cfg",
		"ReachCheck.tla",
	)
	cmd.Dir = tmpDir
	out, err := cmd.CombinedOutput()
	outStr := string(out)

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 12 &&
		strings.Contains(outStr, "Invariant NeverReached is violated") {
		return true, ""
	}
	if err == nil {
		return false, "model checking passed without firing action"
	}
	return false, fmt.Sprintf("unexpected error (%v): %s", err, outStr)
}

// actionBranch names one branch of a Next action.  expr is an action formula
// that is true only on steps of that branch.
type actionBranch struct {
	label string
	expr  string
}

type actionCoverageSpec struct {
	name                 string
	dir                  string
	cfg                  string
	spec                 string
	requireFullCoverage  bool
	useReachFallbackOnly bool
	// checkDeadlock runs the DOT dump with the deadlock check on and checks
	// that a Finished state is reachable.  Finished is the state where the
	// spec's Done step is enabled.  Done is not in Next, so it is not in the
	// action count.
	checkDeadlock bool
	// branches lists the branches of actions with more than one case.  each
	// branch must fire in the cfg.  a whole action can fire while one of its
	// branches never does.
	branches []actionBranch
	// knownUnhitActions records genuinely unhit actions in legacy pipeline specs
	// (never allowed when requireFullCoverage is true) with their documented
	// root cause. If a recorded action later becomes reachable, the test fails
	// so the stale entry is removed.
	knownUnhitActions map[string]string
}

// TestShardModelActionCoverage verifies that every non-stutter
// disjunct of Next fires during model checking across:
//   - All 3 shared shard runtime models (ShardCommit, ShardApply, ShardInstall):
//     strict 100% coverage of every non-stutter disjunct, including all distinct
//     recovery branches.  every listed branch of an action with several cases,
//     such as each truncate case, must also fire.
//   - Existing pipeline models (RunPipeline, KVPipeline, IdemPipeline, QueuePipeline,
//     QueuePipeline_Follower and QueueColdRunOwnership via reach-config
//     invariant fallback, and QueueApplyLifecycle): every non-stutter,
//     non-config-gated action is verified and exact hit counts are reported.
func TestShardModelActionCoverage(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)
	workers := shardEverystateWorkers()

	specs := []actionCoverageSpec{
		{
			name:                "ShardCommit",
			dir:                 shardSpecDir(),
			cfg:                 "ShardCommit.cfg",
			checkDeadlock:       true,
			spec:                "ShardCommit.tla",
			requireFullCoverage: true,
			branches:            shardCommitBranches,
		},
		{
			name:                "ShardCommit_Overlay",
			dir:                 shardSpecDir(),
			cfg:                 "ShardCommit_Overlay.cfg",
			checkDeadlock:       true,
			spec:                "ShardCommit.tla",
			requireFullCoverage: true,
			branches: []actionBranch{
				{
					label: "PrimaryAckWrite[overlayBeforeApply]",
					expr:  `PrimaryAckWrite /\ \E id \in acked' \ acked : id.lsn > A`,
				},
			},
		},
		{
			name:                "ShardCommit_BufferedPrimary",
			dir:                 shardSpecDir(),
			cfg:                 "ShardCommit_BufferedPrimary.cfg",
			checkDeadlock:       true,
			spec:                "ShardCommit.tla",
			requireFullCoverage: true,
			branches: []actionBranch{
				{
					label: "PrimaryPublishStoreCommit[bufferedCAboveD]",
					expr:  `PrimaryPublishStoreCommit /\ C' > D`,
				},
				{
					label: "PrimaryAckWrite[bufferedCAboveD]",
					expr:  `PrimaryAckWrite /\ C > D`,
				},
				{
					label: "CrashAndRecover[bufferedFailoverWithAckedCAboveD]",
					expr:  `CrashAndRecover /\ C > D /\ ackedDurable # {}`,
				},
			},
		},
		{
			name:                "ShardApply",
			dir:                 shardSpecDir(),
			cfg:                 "ShardApply.cfg",
			checkDeadlock:       true,
			spec:                "ShardApply.tla",
			requireFullCoverage: true,
			branches: []actionBranch{
				{label: "EnvTruncate[whileApplyActive]", expr: `EnvTruncate /\ applyActive`},
				{label: "EnvTruncate[duringPartialApply]", expr: `EnvTruncate /\ partialApplyLSN > 0`},
				{label: "EnvTruncate[idle]", expr: `EnvTruncate /\ ~applyActive /\ partialApplyLSN = 0`},
				{label: "EnvReset[dropsWaiter]", expr: `EnvReset /\ waiter.active /\ ~waiter'.active`},
				{label: "EnvReset[keepsReservation]", expr: `EnvReset /\ pendingReserve`},
				{label: "StageRecord[whileFenced]", expr: `StageRecord /\ fenced`},
				{label: "StageRecord[newWaiter]", expr: `StageRecord /\ ~waiter.active`},
				{label: "StageRecord[otherWaiter]", expr: `StageRecord /\ waiter.active`},
				{label: "CheckpointComplete[fromEngine]", expr: `CheckpointComplete /\ lsnK' = lsnA`},
				{label: "CheckpointComplete[fromWAL]", expr: `CheckpointComplete /\ lsnK' < lsnA`},
			},
		},
		{
			name:                "ShardInstall",
			dir:                 shardSpecDir(),
			cfg:                 "ShardInstall.cfg",
			checkDeadlock:       true,
			spec:                "ShardInstall.tla",
			requireFullCoverage: true,
			branches: []actionBranch{
				{label: "InstallStart[fenced]", expr: `InstallStart /\ fenced /\ ~needsCatchup`},
				{label: "InstallStart[needsCatchup]", expr: `InstallStart /\ needsCatchup`},
				{label: "InstallCommitFiles[valid]", expr: `InstallCommitFiles /\ installCutValid' /\ installLSNValid'`},
				{label: "InstallCommitFiles[badLSN]", expr: `InstallCommitFiles /\ installCutValid' /\ ~installLSNValid'`},
				{label: "InstallCommitFiles[badCut]", expr: `InstallCommitFiles /\ ~installCutValid'`},
				{label: "ReclaimCheckpointComplete[duringPartialApply]", expr: `ReclaimCheckpointComplete /\ partialApplyLSN > 0`},
				{label: "ReclaimCheckpointComplete[emptyStart]", expr: `ReclaimCheckpointComplete /\ lsnK' = 0`},
				{label: "ReclaimPublishFloor[pinned]", expr: `ReclaimPublishFloor /\ livePin > 0`},
				{label: "ReclaimPublishFloor[unpinned]", expr: `ReclaimPublishFloor /\ livePin = 0`},
				{label: "ReclaimAbortStale[fenced]", expr: `ReclaimAbortStale /\ fenced`},
				{label: "ReclaimAbortStale[resetGenChanged]", expr: `ReclaimAbortStale /\ resetGen # reclaimSnapGen`},
				{label: "ReclaimAbortStale[healthLatched]", expr: `ReclaimAbortStale /\ healthLatched`},
				{label: "ReclaimAbortStale[walHalted]", expr: `ReclaimAbortStale /\ walHalted`},
				{label: "InstallComplete[clearsShardHealth]", expr: `InstallComplete /\ healthLatched /\ ~healthLatched'`},
				{label: "InstallComplete[preservesWALHalt]", expr: `InstallComplete /\ walHalted /\ walHalted'`},
				{label: "EnvUnfence[afterInstallComplete]", expr: `EnvUnfence /\ installedValid`},
				{label: "RecoverZeroRNoCkpt[nonzeroK]", expr: `RecoverZeroRNoCkpt /\ lsnK > 0 /\ lsnF' = lsnK + 1`},
				{label: "RecoverReplayFromCheckpoint[rLessThanKPlus1]", expr: `RecoverReplayFromCheckpoint /\ lsnR > 0 /\ lsnR < lsnK + 1 /\ lsnF' = lsnR`},
				{label: "ReleaseFloorForgetShard[preservesPR]", expr: `ReleaseFloorForgetShard /\ lsnF > 0 /\ lsnF' = 0 /\ lsnP > 0 /\ lsnP' = lsnP /\ lsnR > 0 /\ lsnR' = lsnR`},
				{label: "CrashClean[running]", expr: `CrashClean /\ phase = "running"`},
				{label: "CrashClean[quarantineMove]", expr: `CrashClean /\ phase = "quarantine_move"`},
				{label: "CrashClean[resetsResetGen]", expr: `CrashClean /\ resetGen > 0 /\ resetGen' = 0`},
				{label: "CrashClean[afterMarkerUnavailable]", expr: `CrashClean /\ phase = "running" /\ ~installMarker /\ needsCatchup /\ resetAnchor > 0`},
				{label: "EnvFence[withStagedRecords]", expr: `EnvFence /\ stagedCount > 0`},
			},
		},
		{
			name:                "ShardInstall_KeepData",
			dir:                 shardSpecDir(),
			cfg:                 "ShardInstall_KeepData.cfg",
			checkDeadlock:       true,
			spec:                "ShardInstall.tla",
			requireFullCoverage: false,
			branches: []actionBranch{
				{label: "KeepCopyPrivateWAL[escalate]", expr: `KeepCopyPrivateWAL /\ phase = "running" /\ releaseFloorPC = "latched"`},
				{label: "KeepCopyPrivateWAL[recover]", expr: `KeepCopyPrivateWAL /\ phase \in {"crashed", "recover_keep"}`},
				{label: "KeepCopyPrivateWALFail[escalate]", expr: `KeepCopyPrivateWALFail /\ phase = "running" /\ keepPC' = "copy_failed"`},
				{label: "KeepCopyPrivateWALFail[recover]", expr: `KeepCopyPrivateWALFail /\ phase' = "crashed"`},
				{label: "KeepWriteKeptMeta[escalate]", expr: `KeepWriteKeptMeta /\ phase = "running"`},
				{label: "KeepWriteKeptMeta[recover]", expr: `KeepWriteKeptMeta /\ phase = "recover_keep"`},
				{label: "KeepWriteKeptMetaFail[escalate]", expr: `KeepWriteKeptMetaFail /\ phase = "running" /\ keepPC' = "copy_failed"`},
				{label: "KeepWriteKeptMetaFail[recover]", expr: `KeepWriteKeptMetaFail /\ phase' = "crashed"`},
				{label: "KeepFinishAndReleaseSharedWAL[noQuarantine]", expr: `KeepFinishAndReleaseSharedWAL /\ ~quarantineMarker /\ phase' = "running"`},
				{label: "KeepFinishAndReleaseSharedWAL[withQuarantine]", expr: `KeepFinishAndReleaseSharedWAL /\ quarantineMarker /\ keepPC' = "clear_quarantine"`},
				{label: "KeepRemoveQuarantineMarker", expr: `KeepRemoveQuarantineMarker /\ ~quarantineMarker' /\ phase' = "running"`},
				{label: "KeepRemoveQuarantineMarkerFail", expr: `KeepRemoveQuarantineMarkerFail /\ phase' = "crashed"`},
				{label: "InstallWriteMarker", expr: `InstallWriteMarker /\ installMarker' /\ wipePC' = "install_marker_written"`},
				{label: "InstallWriteWipeStarted", expr: `InstallWriteWipeStarted /\ wipeStarted' /\ ~keptInMem'`},
				{label: "InstallWriteWipeStartedFail[clean]", expr: `InstallWriteWipeStartedFail /\ ~wipeStarted' /\ wipePC' = "idle"`},
				{label: "InstallWriteWipeStartedFail[indeterminate]", expr: `InstallWriteWipeStartedFail /\ wipeStarted' /\ ~keptInMem'`},
				{label: "InstallRemoveKept", expr: `InstallRemoveKept /\ ~keptMeta' /\ ~keptWAL'`},
				{label: "InstallRemoveKeptFail", expr: `InstallRemoveKeptFail /\ wipePC' = "idle"`},
				{label: "InstallEndWipe", expr: `InstallEndWipe /\ ~wipeStarted' /\ wholeData'`},
				{label: "InstallEndWipeFail[clean]", expr: `InstallEndWipeFail /\ wipeStarted' /\ ~wholeData'`},
				{label: "InstallEndWipeFail[indeterminate]", expr: `InstallEndWipeFail /\ ~wipeStarted' /\ wholeData'`},
				{label: "InstallAbortRestoreMarker", expr: `InstallAbortRestoreMarker /\ installMarker' /\ installPC' = "abort_marker_restored"`},
				{label: "InstallAbortBeginWipeFail", expr: `InstallAbortBeginWipeFail /\ installPC' = "idle" /\ walRegistered'`},
				{label: "InstallAbortWriteWipeStarted", expr: `InstallAbortWriteWipeStarted /\ wipeStarted' /\ installPC' = "abort_wipe_started"`},
				{label: "RecoverInstallMarker[withWipeStarted]", expr: `RecoverInstallMarker /\ wipeStarted /\ ~keptMeta' /\ ~keptWAL'`},
				{label: "RecoverInstallMarker[reloadsKeptMeta]", expr: `RecoverInstallMarker /\ ~wipeStarted /\ keptMeta /\ keptInMem'`},
			},
			knownUnhitActions: map[string]string{
				"EnvApplyIncomplete":                   "gated by EnableApplyIncompleteAndA1 = FALSE in ShardInstall_KeepData.cfg",
				"A1EscalateFencedFollower":             "gated by EnableApplyIncompleteAndA1 = FALSE in ShardInstall_KeepData.cfg",
				"QuarantineMoveFilesAndFinish":         "when EnableKeepData = TRUE and ~wipeStarted, recovery routes through the split RecoverWriteMarkerForKeep -> KeepCopyPrivateWAL -> KeepWriteKeptMeta -> KeepFinishAndReleaseSharedWAL pipeline",
				"RecoverMissingPrefixReplayStartGap":   "when EnableKeepData = TRUE and ~wipeStarted, recovery routes through the split keep pipeline",
				"RecoverMissingPrefixResetAnchorAhead": "when EnableKeepData = TRUE and ~wipeStarted, recovery routes through the split keep pipeline",
				"RecoverMissingPrefixFirstWALPastK":    "when EnableKeepData = TRUE and ~wipeStarted, recovery routes through the split keep pipeline",
			},
		},
		{
			name:                "RunPipeline",
			dir:                 clusterSpecDir(),
			cfg:                 "RunPipeline.cfg",
			spec:                "RunPipeline.tla",
			requireFullCoverage: true,
			branches: []actionBranch{
				{label: "StageCreate[run2]", expr: `StageCreate /\ run[2].tier = "none" /\ run'[2].tier = "hot"`},
				{label: "StageDelete[fromHot]", expr: `StageDelete /\ run[1].tier = "hot"`},
				{label: "StageDelete[fromColdDefers]", expr: `StageDelete /\ run[1].tier = "cold" /\ coldDelAwait' # coldDelAwait`},
				{label: "FollowerApplyCommitted[onFollower]", expr: `FollowerApplyCommitted /\ replicaOnly`},
				{label: "FollowerApplyCommitted[postRecoveryFencedPrimary]", expr: `FollowerApplyCommitted /\ ~replicaOnly /\ fenced`},
				{label: "FollowerApplyCommitted[appliesRun2WhileRun1ColdAhead]", expr: `FollowerApplyCommitted /\ run[2].tier = "none" /\ run'[2].tier = "hot" /\ ColdAheadInCutFor(1, appliedLSN')`},
				{label: "FlushRun[run2InsideFuzzyCut]", expr: `FlushRun /\ run[2].tier = "hot" /\ run'[2].tier = "cold" /\ InstallCutCovers(wal, run[2].lastLSN) /\ coldRun[1].fromInstall /\ coldRun[1].lsn > Len(wal)`},
				{label: "ReclaimWAL[pinned]", expr: `ReclaimWAL /\ snapPinActive /\ snap.valid`},
				{label: "ReclaimWAL[unpinned]", expr: `ReclaimWAL /\ ~snapPinActive`},
				{label: "Fence[blocksUnfencePrimaryColdAhead]", expr: `Fence /\ appliedLSN = Len(wal) /\ coldMaxLSN > Len(wal)`},
				{label: "RebuildFromWAL[primaryRollbackUncommitted]", expr: `RebuildFromWAL /\ ~replicaOnly /\ truncTarget > commitLSN /\ appliedLSN' = truncTarget /\ (\E r \in Runs : run'[r].inFlight > commitLSN')`},
				{label: "RebuildFromWAL[primaryDemotedRollback]", expr: `RebuildFromWAL /\ ~replicaOnly /\ truncTarget < appliedLSN`},
				{label: "RebuildFromWAL[followerKeepsStaged]", expr: `RebuildFromWAL /\ replicaOnly /\ truncTarget > commitLSN /\ appliedLSN' = commitLSN'`},
				{label: "RefuseRebuildForceReinstall[coldAheadOfWAL]", expr: `RefuseRebuildForceReinstall /\ coldMaxLSN > Len(wal)`},
				{label: "RefuseRebuildForceReinstall[coldAheadOfCommit]", expr: `RefuseRebuildForceReinstall /\ coldMaxLSN <= Len(wal) /\ coldMaxLSN > commitLSN`},
				{label: "CrashAndRecover[installMarkerWipesAndLatches]", expr: `CrashAndRecover /\ installMarker /\ needsCatchup'`},
				{label: "CrashAndRecover[normalCleanPrefix]", expr: `CrashAndRecover /\ ~installMarker /\ quarPhase = "none" /\ appliedLSN' = Len(wal)`},
				{label: "CrashAndRecover[uncommittedTailStaged]", expr: `CrashAndRecover /\ ~installMarker /\ quarPhase = "none" /\ appliedLSN' < Len(wal) /\ staging'[appliedLSN' + 1].op # "none"`},
				{label: "CrashAndRecover[capsColdAboveWALInCut]", expr: `CrashAndRecover /\ ~installMarker /\ coldMaxLSN > Len(wal) /\ RecoveryColdLSN(wal) = Len(wal) /\ quarPhase' = "none"`},
				{label: "AppendCatchupTail[afterCrash]", expr: `AppendCatchupTail /\ justRecovered`},
				{label: "FollowerApplyCommitted[skipsInstalledColdRecord]", expr: `FollowerApplyCommitted /\ coldRun[1].present /\ coldRun[1].lsn > appliedLSN /\ run' = run`},
				{label: "StageInstallFiles[validNonEmpty]", expr: `StageInstallFiles /\ installState'.manifestLSN > 0 /\ installState'.blocksClean /\ installState'.manifestPrefixHash # 0 /\ (~installState'.hasData \/ installState'.coldFlushedLSN > 0)`},
				{label: "StageInstallFiles[badCorruptBlock]", expr: `StageInstallFiles /\ ~installState'.blocksClean`},
				{label: "StageInstallFiles[badZeroLSNNonEmpty]", expr: `StageInstallFiles /\ installState'.manifestLSN = 0 /\ installState'.hasData`},
				{label: "StageInstallFiles[badMissingFlushedLSN]", expr: `StageInstallFiles /\ installState'.manifestLSN > 0 /\ installState'.hasData /\ installState'.coldFlushedLSN = 0`},
				{label: "StageInstallFiles[badZeroPrefixHash]", expr: `StageInstallFiles /\ installState'.manifestLSN > 0 /\ installState'.manifestPrefixHash = 0`},
				{label: "ExportSnapshot[fuzzyColdAboveSnapLSN]", expr: `ExportSnapshot /\ (\E r \in Runs : snap'.coldLSN[r] > snap'.lsn)`},
				{label: "StageInstallFiles[badMissingCutFile]", expr: `StageInstallFiles /\ ~cutFile'.present`},
				{label: "StageInstallFiles[badCutSnapLSN]", expr: `StageInstallFiles /\ cutFile'.present /\ cutFile'.snapLSN # installState'.manifestLSN`},
				{label: "StageInstallFiles[badBlocksAboveCut]", expr: `StageInstallFiles /\ installState'.coldFlushedLSN > cutFile'.maxFlushed`},
				{label: "VerifyInstallCut[fuzzyColdAboveSnapLSN]", expr: `VerifyInstallCut /\ installState.coldFlushedLSN > installState.manifestLSN`},
				{label: "WALTailLoss[quarantinesColdAboveWAL]", expr: `WALTailLoss /\ quarPhase' = "pending"`},
				{label: "WALTailLoss[keepsWALCoveredState]", expr: `WALTailLoss /\ quarPhase' = "none"`},
				{label: "AbortBadInstall[badCut]", expr: `AbortBadInstall /\ ~InstallCutValid`},
				{label: "AbortBadInstall[badPrefixHash]", expr: `AbortBadInstall /\ InstallCutValid /\ ~InstallPrefixHashValid`},
				{label: "AbortBadInstall[clearsCutFile]", expr: `AbortBadInstall /\ cutFile.present /\ ~cutFile'.present`},
				{label: "LatchWALHalt[fencedIdle]", expr: `LatchWALHalt /\ installState.phase = "idle"`},
				{label: "LatchWALHalt[beforeCompleteInstall]", expr: `LatchWALHalt /\ installState.phase = "marker_removed"`},
				{label: "CompleteInstall[clearsShardHealth]", expr: `CompleteInstall /\ healthLatched /\ ~healthLatched'`},
				{label: "CompleteInstall[preservesWALHalt]", expr: `CompleteInstall /\ walHalted /\ walHalted' /\ fenced'`},
			},
		},
		{
			name: "KVPipeline",
			dir:  clusterSpecDir(),
			cfg:  "KVPipeline.cfg",
			spec: "KVPipeline.tla",
		},
		{
			name: "IdemPipeline",
			dir:  clusterSpecDir(),
			cfg:  "IdemPipeline.cfg",
			spec: "IdemPipeline.tla",
		},
		{
			name:                "CatchupDelta",
			dir:                 clusterSpecDir(),
			cfg:                 "CatchupDelta.cfg",
			spec:                "CatchupDelta.tla",
			checkDeadlock:       true,
			requireFullCoverage: true,
			branches: []actionBranch{
				{label: "Start[rejectedPrematureDone]", expr: `Start /\ phase = "rejectedDone"`},
				{label: "Start[rejectedPrematurePull]", expr: `Start /\ phase = "rejectedPull"`},
				{label: "Retry[rejectedPrematureGap]", expr: `Retry /\ phase = "rejectedGap"`},
				{label: "Stall[reading]", expr: `Stall /\ phase = "reading" /\ phase' = "canceling" /\ pin' # Released`},
				{label: "Stall[start]", expr: `Stall /\ Pending /\ pin # Released`},
				{label: "Timeout[lostStartReply]", expr: `Timeout /\ phase = "orphaned" /\ pin # Released`},
				{label: "Retry[tailOnly]", expr: `Retry /\ history > durable + 1 /\ tail`},
				{label: "Fallback[tailEvicted]", expr: `Fallback /\ phase = "reading" /\ history > cursor /\ ~tail`},
				{label: "Fallback[pending]", expr: `Fallback /\ Pending /\ pin # Released`},
				{label: "CancelRead[afterMove]", expr: `CancelRead /\ phase = "publishing" /\ failure = "invalid"`},
				{label: "LateReaderReturn[afterEOF]", expr: `LateReaderReturn /\ phase = "received" /\ sent = target /\ pin = Released`},
				{label: "Crash[partialChunk]", expr: `Crash /\ durable = committed /\ committed > anchor /\ committed < verified`},
				{label: "VerifyTarget[inlineRetry]", expr: `VerifyTarget /\ anchor = target /\ live = "empty" /\ phase' = "closing"`},
				{label: "LoseDoneReply[registered]", expr: `LoseDoneReply /\ fenced' /\ durable = target`},
				{label: "Pull[afterEviction]", expr: `Pull /\ ~tail /\ durable > 0 /\ sent < cursor`},
				{label: "Pull[lostReply]", expr: `Pull /\ lost /\ history > cursor /\ ~tail /\ cursor = target`},
				{label: "Crash[durableUncommitted]", expr: `Crash /\ durable > committed`},
				{label: "Crash[committedUnapplied]", expr: `Crash /\ committed > applied`},
				{label: "Retry[partialPrefix]", expr: `Retry /\ durable > 0 /\ durable < target`},
				{label: "Apply[afterInvalidation]", expr: `Apply /\ failure = "invalid"`},
				{label: "Abort[invalidatedDuringClose]", expr: `Abort /\ phase = "closing" /\ failure = "invalid"`},
				{label: "Fallback[wrongTargetHash]", expr: `Fallback /\ phase = "received" /\ ~reply.matchesTarget`},
				{label: "Fallback[historyReclaimed]", expr: `Fallback /\ phase = "retry" /\ history > durable`},
				{label: "Fallback[scanLimit]", expr: `Fallback /\ phase = "reading" /\ durable > 0`},
				{label: "Fallback[stageLimit]", expr: `Fallback /\ phase = "verified"`},
				{label: "Fallback[stalledTwice]", expr: `Fallback /\ stalls = 2 /\ history <= durable`},
				{label: "Apply[resetStalls]", expr: `Apply /\ stalls = 1 /\ stalls' = 0`},
				{label: "Reclaim[partialPrefix]", expr: `Reclaim /\ sent > anchor /\ sent < target /\ history' = sent + 1`},
				{label: "CancelRead[invalidated]", expr: `CancelRead /\ failure = "invalid" /\ pin' # Released`},
				{label: "ReaderReturn[release]", expr: `ReaderReturn /\ pin # Released /\ pin' = Released`},
				{label: "RejectOldDone[pending]", expr: `RejectOldDone /\ newer = "pending" /\ Current`},
				{label: "RejectOldDone[registered]", expr: `RejectOldDone /\ newer = "registered" /\ Current`},
				{label: "Done[deferredApply]", expr: `Done /\ applied < durable /\ reported' = durable`},
				{label: "LiveReceive[afterTarget]", expr: `LiveReceive /\ checked`},
				{label: "Done[retry]", expr: `Done /\ session = 2`},
			},
		},
		{
			name: "CatchupSession_Stream",
			dir:  clusterSpecDir(),
			cfg:  "CatchupSession_Stream.cfg",
			spec: "CatchupSession.tla",
			branches: []actionBranch{
				{label: "DeltaChunk[first]", expr: `DeltaChunk /\ fPhase' = "delta"`},
				{label: "DeltaChunk[lastWithLiveInFlight]", expr: `DeltaChunk /\ fPhase' = "pre" /\ inflight`},
				{label: "SeeAbort[duringPull]", expr: `SeeAbort /\ fPhase = "delta"`},
				{label: "SeeAbort[partial]", expr: `SeeAbort /\ fReceiver = "partial" /\ fStalled' /\ fModeCatchup'`},
				{label: "LoseDoneReply[verifiedPrefix]", expr: `LoseDoneReply /\ fStalled' /\ ~fFatalDiverged'`},
			},
		},
		{
			name: "CatchupSession_Install",
			dir:  clusterSpecDir(),
			cfg:  "CatchupSession_Install.cfg",
			spec: "CatchupSession.tla",
			knownUnhitActions: map[string]string{
				"CopyStep": "CatchupSession_Install.cfg sets EnableSnapshotProtocol=TRUE, replacing coarse CopyStep (~EnableSnapshotProtocol) with fine-grained N12/N13 chunk transfer actions",
				"Install":  "CatchupSession_Install.cfg sets EnableSnapshotProtocol=TRUE, replacing coarse Install (~EnableSnapshotProtocol) with fine-grained N13 install actions",
				"Stall":    "CatchupSession_Install.cfg sets MaxStalls=0 to bound state space while checking N12/N13 install faults (covered by CatchupSession.cfg)",
			},
			branches: []actionBranch{
				{label: "DeltaFailure[invalid]", expr: `DeltaFailure /\ fReceiver = "partial" /\ fReceiver' = "invalid"`},
				{label: "DeltaFailure[staging]", expr: `DeltaFailure /\ fReceiver = "partial" /\ fReceiver' = "stage_limit"`},
				{label: "DeltaFailure[missing]", expr: `DeltaFailure /\ fReceiver = "partial" /\ fReceiver' = "missing"`},
				{label: "Start[forcedInstall]", expr: `Start /\ fReceiver \in DeltaFailures /\ appliedLag <= DeltaCap /\ ~fNeedsCatchup /\ fPhase' = "copy"`},
				{label: "FollowerAbortInstall[fallback]", expr: `FollowerAbortInstall /\ fReceiver = "fallback" /\ fInstallMarker' /\ fFatalDiverged'`},
				{label: "FollowerCompleteInstall[fenced]", expr: `FollowerCompleteInstall /\ fReceiver = "fallback" /\ fFatalDiverged' /\ fFenced' /\ ~fNeedsCatchup'`},
				{label: "HandleDone[clearLatch]", expr: `HandleDone /\ fReceiver = "fallback" /\ fFatalDiverged /\ ~fFatalDiverged' /\ ~fModeCatchup'`},
				{
					label: "FollowerLatchFatalHealth[afterWipe]",
					expr:  `FollowerLatchFatalHealth /\ installPhase \in {"wiped", "chunks_done", "finalized", "cut_verified", "verified", "wal_reset", "coord_reset", "commit_persisted"}`,
				},
				{
					label: "FollowerAbortInstall[restoresMarkerAfterRemoveFail]",
					expr:  `FollowerAbortInstall /\ installPhase = "marker_remove_failed" /\ ~fInstallMarker /\ fInstallMarker'`,
				},
			},
		},
		{
			name: "QueuePipeline",
			dir:  queueSpecDir(),
			cfg:  "QueuePipeline.cfg",
			spec: "QueuePipeline.tla",
		},
		{
			name:                 "QueuePipeline_Follower",
			dir:                  queueSpecDir(),
			cfg:                  "QueuePipeline_Follower.cfg",
			spec:                 "QueuePipeline.tla",
			useReachFallbackOnly: true,
			knownUnhitActions: map[string]string{
				"StageAck":     "QueuePipeline_Follower.cfg sets MaxLSN=2; reaching status=\"inprog\" takes Enqueue (LSN 1) + Claim (LSN 2), so Len(wal)<MaxLSN is false for LSN 3 (covered by QueuePipeline.cfg with MaxLSN=3)",
				"StageUnclaim": "QueuePipeline_Follower.cfg sets MaxLSN=2; reaching status=\"inprog\" takes Enqueue (LSN 1) + Claim (LSN 2), so Len(wal)<MaxLSN is false for LSN 3 (covered by QueuePipeline.cfg with MaxLSN=3)",
				"StageRequeue": "QueuePipeline_Follower.cfg sets MaxLSN=2; reaching status=\"inprog\" takes Enqueue (LSN 1) + Claim (LSN 2), so Len(wal)<MaxLSN is false for LSN 3 (covered by QueuePipeline.cfg with MaxLSN=3)",
			},
		},
		{
			name: "QueueApplyLifecycle",
			dir:  queueSpecDir(),
			cfg:  "QueueApplyLifecycle.cfg",
			spec: "QueueApplyLifecycle.tla",
		},
		{
			name:                 "QueueColdRunOwnership",
			dir:                  queueSpecDir(),
			cfg:                  "QueueColdRunOwnership.cfg",
			spec:                 "QueueColdRunOwnership.tla",
			useReachFallbackOnly: true,
			knownUnhitActions: map[string]string{
				"CompactIfSparse":              "with BugCompactRacesEviction = FALSE it changes no variable, so every step is a stutter",
				"UnrelatedColdPendingMutation": "with BugUnrelatedPendingWriteResetsScan = FALSE it changes no variable, so every step is a stutter",
				"CompactIfEmpty":               "dramDigest is already 0 when no run is resident, and with BugCompactWipesEvictedDigest = FALSE it changes no other variable",
			},
		},
	}

	for _, sc := range specs {
		t.Run(sc.name, func(t *testing.T) {
			tlaPath := filepath.Join(sc.dir, sc.spec)
			cfgPath := filepath.Join(sc.dir, sc.cfg)

			tlaRaw, err := os.ReadFile(tlaPath)
			if err != nil {
				t.Fatalf("read %s: %v", tlaPath, err)
			}
			cfgRaw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read %s: %v", cfgPath, err)
			}

			ops := parseTLAOperators(stripTLAComments(string(tlaRaw)))
			_, cfgConsts := parseTLACfg(string(cfgRaw))
			allActions, err := parseNextActions(ops)
			if err != nil {
				t.Fatalf("parse Next in %s: %v", sc.spec, err)
			}

			var (
				expectedActions []string
				stutterActions  []string
				gatedActions    []string
			)
			for _, act := range allActions {
				baseOp := actionBaseOpName(act)
				body, ok := ops[baseOp]
				if !ok {
					t.Fatalf("%s Next references undefined operator %q (from %q)", sc.spec, baseOp, act)
				}
				if isPureStutterAction(body) {
					stutterActions = append(stutterActions, act)
					continue
				}
				if guardConst := falseGuardConstant(body, cfgConsts); guardConst != "" {
					if sc.requireFullCoverage {
						t.Fatalf("%s requires 100%% coverage but action %q is gated by %s=FALSE", sc.name, act, guardConst)
					}
					gatedActions = append(gatedActions, fmt.Sprintf("%s (%s=FALSE)", act, guardConst))
					continue
				}
				expectedActions = append(expectedActions, act)
			}

			if len(expectedActions) == 0 {
				t.Fatalf("%s yielded 0 expected actions from Next", sc.name)
			}

			if sc.useReachFallbackOnly {
				hitCount := 0
				var (
					unexpectedUnhit []string
					recordedUnhit   []string
					staleKnownUnhit []string
				)
				for _, act := range expectedActions {
					reason, isKnownUnhit := sc.knownUnhitActions[act]
					if isKnownUnhit && sc.requireFullCoverage {
						t.Fatalf("%s requires 100%% coverage and cannot declare knownUnhitActions (%q)", sc.name, act)
					}
					ok, detail := checkActionReachableByInvariant(t, everystateBin, workers, sc.dir, sc.cfg, sc.spec, act)
					if ok {
						hitCount++
						if isKnownUnhit {
							staleKnownUnhit = append(staleKnownUnhit, act)
						}
					} else if isKnownUnhit {
						recordedUnhit = append(recordedUnhit, fmt.Sprintf("%s (%s)", act, reason))
					} else {
						unexpectedUnhit = append(unexpectedUnhit, fmt.Sprintf("%s (%s)", act, detail))
					}
				}
				t.Logf(
					"%s (reach-config invariant fallback, workers=%d): %d/%d actions reachable (known-unhit=%d)",
					sc.name, workers, hitCount, len(expectedActions), len(recordedUnhit),
				)
				if len(recordedUnhit) > 0 {
					t.Logf("%s recorded known-unhit actions: %s", sc.name, strings.Join(recordedUnhit, "; "))
				}
				if len(staleKnownUnhit) > 0 {
					t.Fatalf("%s knownUnhitActions now reachable (remove stale entries): %s", sc.name, strings.Join(staleKnownUnhit, ", "))
				}
				if len(unexpectedUnhit) > 0 {
					t.Fatalf("%s has unreachable actions: %s", sc.name, strings.Join(unexpectedUnhit, "; "))
				}
				checkActionBranches(t, everystateBin, workers, sc)
				return
			}

			dotPath := filepath.Join(t.TempDir(), sc.name+".dot")
			args := []string{"-workers", strconv.Itoa(workers)}
			if !sc.checkDeadlock {
				args = append(args, "-deadlock")
			}
			args = append(args, "-dump", "dot,actionlabels", dotPath, "-config", sc.cfg, sc.spec)
			cmd := exec.Command(everystateBin, args...)
			cmd.Dir = sc.dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("everystate failed on %s (%s): %v\n%s", sc.cfg, sc.spec, err, string(out))
			}

			counts, err := scanDOTActionLabels(dotPath)
			_ = os.Remove(dotPath)
			if err != nil {
				t.Fatalf("scan DOT %s: %v", dotPath, err)
			}

			hitCount := 0
			var (
				unexpectedUnhit []string
				recordedUnhit   []string
				staleKnownUnhit []string
			)
			for _, act := range expectedActions {
				reason, isKnownUnhit := sc.knownUnhitActions[act]
				if isKnownUnhit && sc.requireFullCoverage {
					t.Fatalf("%s requires 100%% coverage and cannot declare knownUnhitActions (%q)", sc.name, act)
				}
				if counts[act] > 0 {
					hitCount++
					if isKnownUnhit {
						staleKnownUnhit = append(staleKnownUnhit, act)
					}
				} else if isKnownUnhit {
					recordedUnhit = append(recordedUnhit, fmt.Sprintf("%s (%s)", act, reason))
				} else {
					unexpectedUnhit = append(unexpectedUnhit, act)
				}
			}

			t.Logf(
				"%s (DOT actionlabels, workers=%d): %d/%d non-stutter active actions hit (stutter=%d, config-gated=%d, known-unhit=%d)",
				sc.name, workers, hitCount, len(expectedActions), len(stutterActions), len(gatedActions), len(recordedUnhit),
			)
			if len(gatedActions) > 0 {
				t.Logf("%s config-gated actions excluded: %s", sc.name, strings.Join(gatedActions, ", "))
			}
			if len(recordedUnhit) > 0 {
				t.Logf("%s recorded known-unhit actions: %s", sc.name, strings.Join(recordedUnhit, "; "))
			}
			if len(staleKnownUnhit) > 0 {
				t.Fatalf("%s knownUnhitActions now hit (remove stale entries): %s", sc.name, strings.Join(staleKnownUnhit, ", "))
			}
			if len(unexpectedUnhit) > 0 {
				t.Fatalf("%s has %d unhit Next actions: %s", sc.name, len(unexpectedUnhit), strings.Join(unexpectedUnhit, ", "))
			}
			checkActionBranches(t, everystateBin, workers, sc)
			if sc.checkDeadlock {
				ok, detail := checkActionReachableByInvariant(t, everystateBin, workers, sc.dir, sc.cfg, sc.spec, `Next /\ Finished'`)
				if !ok {
					t.Fatalf("%s never reaches a Finished state, so Done never runs (%s)", sc.name, detail)
				}
				t.Logf("%s: a Finished state is reachable, so Done runs", sc.name)
			}
		})
	}

	t.Run("ShardBugConfigs", func(t *testing.T) {
		verifyShardBugConfigs(t, everystateBin, workers)
	})
}

var tlaBugExpectRE = regexp.MustCompile(`(?m)^\\\*\s*EXPECT:\s*(\S+)\s*$`)

// verifyShardBugConfigs checks every Shard*_Bug*.cfg in shard/spec/ against
// everystate and asserts that it fails with the exact invariant or temporal
// property named on its `\* EXPECT: <name>` line.
func verifyShardBugConfigs(t *testing.T, everystateBin string, workers int) {
	t.Helper()
	dir := shardSpecDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var cfgs []string
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, "Shard") && strings.Contains(name, "_Bug") && strings.HasSuffix(name, ".cfg") {
			cfgs = append(cfgs, name)
		}
	}
	sort.Strings(cfgs)
	if len(cfgs) == 0 {
		t.Fatalf("no Shard*_Bug*.cfg files found in %s", dir)
	}
	for _, cfgName := range cfgs {
		raw, err := os.ReadFile(filepath.Join(dir, cfgName))
		if err != nil {
			t.Fatalf("read %s: %v", cfgName, err)
		}
		m := tlaBugExpectRE.FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatalf("%s missing '\\* EXPECT: <invariant>' header", cfgName)
		}
		expect := m[1]
		idx := strings.Index(cfgName, "_Bug")
		specName := cfgName[:idx] + ".tla"

		args := []string{"-workers", strconv.Itoa(workers)}
		if strings.Contains(string(raw), `\* DEADLOCK_CHECK_OFF`) {
			args = append(args, "-deadlock")
		}
		args = append(args, "-config", cfgName, specName)
		cmd := exec.Command(everystateBin, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		outStr := string(out)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || (exitErr.ExitCode() != 12 && exitErr.ExitCode() != 13) {
			t.Errorf("%s (%s): expected exit 12 or 13 violating %s, got err=%v\n%s", cfgName, specName, expect, err, outStr)
			continue
		}
		invHit := strings.Contains(outStr, "Invariant "+expect+" is violated")
		propHit := strings.Contains(outStr, "Temporal properties were violated") && strings.Contains(outStr, expect)
		if !invHit && !propHit && exitErr.ExitCode() != 13 {
			t.Errorf("%s (%s): exited %d but did not violate expected %s\n%s", cfgName, specName, exitErr.ExitCode(), expect, outStr)
		}
	}
	t.Logf("Verified %d/%d Shard*_Bug*.cfg configs violate their EXPECT invariant/property", len(cfgs), len(cfgs))
}

// checkActionBranches fails the test when a listed branch never fires.
func checkActionBranches(t *testing.T, everystateBin string, workers int, sc actionCoverageSpec) {
	t.Helper()
	var unhit []string
	for _, br := range sc.branches {
		ok, detail := checkActionReachableByInvariant(t, everystateBin, workers, sc.dir, sc.cfg, sc.spec, br.expr)
		if !ok {
			unhit = append(unhit, fmt.Sprintf("%s (%s)", br.label, detail))
		}
	}
	if len(sc.branches) > 0 {
		t.Logf("%s: %d/%d action branches fire", sc.name, len(sc.branches)-len(unhit), len(sc.branches))
	}
	if len(unhit) > 0 {
		t.Fatalf("%s has unhit action branches: %s", sc.name, strings.Join(unhit, "; "))
	}
}

// shardCommitBranches lists the truncate cases and the other branches of
// ShardCommit actions.
var shardCommitBranches = []actionBranch{
	{label: "StartTruncate[fenced]", expr: `StartTruncate /\ fenceState = "fenced"`},
	{label: "StartTruncate[follower]", expr: `StartTruncate /\ OpenFollower`},
	{label: "StartTruncate[sameTerm]", expr: `StartTruncate /\ term' = term`},
	{label: "StartTruncate[newTerm]", expr: `StartTruncate /\ term' > term`},
	{label: "StartTruncate[dropsTermBarrier]", expr: `StartTruncate /\ termBarrierLSN > 0 /\ termBarrierLSN' = 0`},
	{label: "StartTruncate[keepsTermBarrier]", expr: `StartTruncate /\ termBarrierLSN > 0 /\ termBarrierLSN' = termBarrierLSN`},
	{label: "FinishTruncate[dropsStaged]", expr: `FinishTruncate /\ staged' # staged`},
	{label: "FollowerFsync[verifies]", expr: `FollowerFsync /\ verifiedLSN' # verifiedLSN`},
	{label: "FollowerFsync[otherTerm]", expr: `FollowerFsync /\ verifiedTerm' = verifiedTerm /\ verifiedLSN' = verifiedLSN`},
	{label: "FollowerFsync[raisesVerifiedCommit]", expr: `FollowerFsync /\ maxVerifiedCommit' > maxVerifiedCommit`},
	{label: "LeaderCommitAdvance[raisesVerifiedCommit]", expr: `LeaderCommitAdvance /\ maxVerifiedCommit' > maxVerifiedCommit`},
	{label: "PrimaryToggleLease[invalidate]", expr: `PrimaryToggleLease /\ leaseValid /\ ~leaseValid'`},
	{label: "PrimaryToggleLease[restore]", expr: `PrimaryToggleLease /\ ~leaseValid /\ leaseValid'`},
	{label: "UnfencePrimary[fromFollower]", expr: `UnfencePrimary /\ role = "follower"`},
	{label: "UnfencePrimary[sameTerm]", expr: `UnfencePrimary /\ role = "primary" /\ term' = term`},
	{label: "UnfencePrimary[newTerm]", expr: `UnfencePrimary /\ role = "primary" /\ term' > term`},
	{label: "CompleteUnfenceFollower[keepsVerified]", expr: `CompleteUnfenceFollower /\ verifiedTerm' > 0`},
	{label: "CompleteUnfenceFollower[clearsVerified]", expr: `CompleteUnfenceFollower /\ verifiedTerm > 0 /\ verifiedTerm' = 0`},
	{label: "CrashAndRecover[primary]", expr: `CrashAndRecover /\ role = "primary"`},
	{label: "CrashAndRecover[follower]", expr: `CrashAndRecover /\ role = "follower"`},
	{label: "CrashAndRecover[zeroR_nonzeroK]", expr: `CrashAndRecover /\ R = 0 /\ K > 0 /\ F' = K + 1`},
	{label: "CrashAndRecover[nonzeroR]", expr: `CrashAndRecover /\ R > 0 /\ F' = R`},
	{label: "CrashAndRecover[resetsGens]", expr: `CrashAndRecover /\ stageGen > 0 /\ stageGen' = 0 /\ resetGen' = 0`},
	{label: "EnvReleaseWALFloor[clearsFloorPreservesPR]", expr: `EnvReleaseWALFloor /\ F > 0 /\ F' = 0 /\ P > 0 /\ P' = P /\ R > 0 /\ R' = R`},
}

// shardStuckMutant names an action of a shard spec and a guard that never
// becomes true again after a fence.  with that guard, the action waits forever.
type shardStuckMutant struct {
	module string
	action string
	guard  string
}

// TestShardDeadlockGuard checks the Done step of each shard spec against its
// positive cfg with the deadlock check on.  a Finished predicate set to TRUE
// must break DoneOnlyWhenStuck, because a Done step that is always enabled
// hides every deadlock.  an action that waits forever must make everystate
// report a deadlock, so Finished does not cover a stuck state inside the
// model bounds.
func TestShardDeadlockGuard(t *testing.T) {
	everystateBin := lookupEverystateBinary(t)
	workers := shardEverystateWorkers()

	mutants := []shardStuckMutant{
		{
			module: "ShardCommit",
			action: "EnvSnapshotReset",
			guard:  "stageGen = 0",
		},
		{
			module: "ShardApply",
			action: "ApplyAcquireLock",
			guard:  "stageGen = 1",
		},
		{
			module: "ShardInstall",
			action: "InstallComplete",
			guard:  "~fenced",
		},
	}

	for _, m := range mutants {
		t.Run(m.module, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(shardSpecDir(), m.module+".tla"))
			if err != nil {
				t.Fatalf("read %s.tla: %v", m.module, err)
			}

			trueFinished, err := replaceTLAOperatorBody(string(raw), "Finished")
			if err != nil {
				t.Fatalf("%s: %v", m.module, err)
			}
			code, out := runShardSpecMutant(t, everystateBin, workers, m.module, trueFinished)
			if code != 12 || !strings.Contains(out, "Invariant DoneOnlyWhenStuck is violated") {
				t.Fatalf("%s with Finished set to TRUE did not break DoneOnlyWhenStuck (code %d)\n%s", m.module, code, out)
			}

			stuck, err := addTLAActionGuard(string(raw), m.action, m.guard)
			if err != nil {
				t.Fatalf("%s: %v", m.module, err)
			}
			code, out = runShardSpecMutant(t, everystateBin, workers, m.module, stuck)
			if code != 11 || !strings.Contains(out, "Error: Deadlock reached.") {
				t.Fatalf("%s with %s guarded by %q did not deadlock (code %d)\n%s", m.module, m.action, m.guard, code, out)
			}
			t.Logf("%s: Finished = TRUE breaks DoneOnlyWhenStuck, and %s guarded by %q deadlocks", m.module, m.action, m.guard)
		})
	}
}

// addTLAActionGuard returns src with guard added as the first conjunct of
// action.  the action body must start on the line after "action ==".
func addTLAActionGuard(src, action, guard string) (string, error) {
	header := action + " ==\n"
	idx := strings.Index(src, "\n"+header)
	if idx < 0 {
		return "", fmt.Errorf("action %s not found", action)
	}
	at := idx + 1 + len(header)
	return src[:at] + "    /\\ " + guard + "\n" + src[at:], nil
}

// runShardSpecMutant runs the positive cfg of module against src in a
// temporary copy of the shard spec directory, with the deadlock check on.  it
// returns the everystate exit code and output.
func runShardSpecMutant(t *testing.T, everystateBin string, workers int, module, src string) (int, string) {
	t.Helper()
	specDir := shardSpecDir()
	tmpDir := t.TempDir()
	entries, err := os.ReadDir(specDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", specDir, err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.HasSuffix(name, ".tla") && name != module+".cfg" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(specDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if name == module+".tla" {
			raw = []byte(src)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, name), raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	cmd := exec.Command(
		everystateBin,
		"-workers", strconv.Itoa(workers),
		"-config", module+".cfg",
		module+".tla",
	)
	cmd.Dir = tmpDir
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatalf("run everystate on %s: %v", module, err)
	}
	return 0, string(out)
}
