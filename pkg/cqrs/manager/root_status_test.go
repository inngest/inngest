package manager

import (
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/tracing/meta"
	"github.com/stretchr/testify/require"
)

func TestRootStatusDoesNotInheritFromChildren(t *testing.T) {
	eachEncoding(t, func(t *testing.T, enc attrEncoding) {
		for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
			t.Run(fmt.Sprint(order), func(t *testing.T) {
				for _, parentID := range []string{"", "0000000000000000"} {
					t.Run("parent="+parentID, func(t *testing.T) {
						rootRow := runRow()
						rootRow.parentSpanID = parentID
						rows := []testSpanRow{
							rootRow,
							stepRow("done", map[string]any{
								meta.Attrs.StepOp.Key():        enums.OpcodeStepRun.String(),
								meta.Attrs.DynamicStatus.Key(): enums.StepStatusCompleted.String(),
							}),
							stepRow("sleep", map[string]any{
								meta.Attrs.StepOp.Key():        enums.OpcodeSleep.String(),
								meta.Attrs.DynamicStatus.Key(): enums.StepStatusWaiting.String(),
							}),
						}
						root := buildRoot(t, enc, []testSpanRow{rows[order[0]], rows[order[1]], rows[order[2]]})
						require.Equal(t, enums.StepStatusRunning, root.Status)
						require.Len(t, root.Children, 2)
						require.Equal(t, enums.StepStatusCompleted, childNamed(root, "done").Status)
						require.Equal(t, enums.StepStatusWaiting, childNamed(root, "sleep").Status)
					})
				}
			})
		}
	})
}

func TestNonRootStatusStillInheritsFromChildren(t *testing.T) {
	eachEncoding(t, func(t *testing.T, enc attrEncoding) {
		for _, initial := range []enums.StepStatus{enums.StepStatusRunning, enums.StepStatusUnknown} {
			for _, ended := range []enums.StepStatus{enums.StepStatusCompleted, enums.StepStatusFailed} {
				t.Run(initial.String()+"/"+ended.String(), func(t *testing.T) {
					step := stepRow("step", map[string]any{meta.Attrs.DynamicStatus.Key(): initial.String()})
					execution := stepRow("execution", map[string]any{meta.Attrs.DynamicStatus.Key(): ended.String()})
					execution.parentSpanID = "step"
					execution.fragments[0]["name"] = meta.SpanNameExecution
					root := buildRoot(t, enc, []testSpanRow{execution, step, runRow()})
					require.Equal(t, enums.StepStatusRunning, root.Status)
					require.Len(t, root.Children, 1)
					require.Equal(t, ended, root.Children[0].Status)
					require.Len(t, root.Children[0].Children, 1)
					require.Equal(t, ended, root.Children[0].Children[0].Status)
				})
			}
		}
	})
}

func TestRootStatusPreservesOwnTerminalStatus(t *testing.T) {
	eachEncoding(t, func(t *testing.T, enc attrEncoding) {
		for _, status := range []enums.StepStatus{enums.StepStatusCompleted, enums.StepStatusFailed, enums.StepStatusCancelled} {
			t.Run(status.String(), func(t *testing.T) {
				row := runRow()
				row.fragments[0]["attributes"] = map[string]any{meta.Attrs.DynamicStatus.Key(): status.String()}
				root := buildRoot(t, enc, []testSpanRow{
					stepRow("done", map[string]any{meta.Attrs.DynamicStatus.Key(): enums.StepStatusCompleted.String()}),
					stepRow("sleep", map[string]any{meta.Attrs.DynamicStatus.Key(): enums.StepStatusWaiting.String()}),
					row,
				})
				require.Equal(t, status, root.Status)
				require.Equal(t, status, *root.Attributes.DynamicStatus)
				require.Len(t, root.Children, 2)
				require.Equal(t, enums.StepStatusCompleted, childNamed(root, "done").Status)
				require.Equal(t, enums.StepStatusWaiting, childNamed(root, "sleep").Status)
			})
		}
	})
}
