package enums

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpcodeObjectReturn(t *testing.T) {
	require.Equal(t, "ObjectReturn", OpcodeObjectReturn.String())

	parsed, err := OpcodeString("ObjectReturn")
	require.NoError(t, err)
	require.Equal(t, OpcodeObjectReturn, parsed)

	byt, err := json.Marshal(OpcodeObjectReturn)
	require.NoError(t, err)
	require.Equal(t, `"ObjectReturn"`, string(byt))

	var op Opcode
	require.NoError(t, json.Unmarshal(byt, &op))
	require.Equal(t, OpcodeObjectReturn, op)

	require.False(t, OpcodeIsSync(OpcodeObjectReturn))
}
