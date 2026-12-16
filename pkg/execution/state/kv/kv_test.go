package kv

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/domain"
	"github.com/stretchr/testify/require"
)

func testKey() Key {
	return Key{
		Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
		Namespace: "steps",
		Key:       "step-1",
	}
}

func TestKeyText(t *testing.T) {
	t.Run("without directory", func(t *testing.T) {
		k := testKey()
		want := k.Tenant.String() + "/steps/step-1"

		require.Equal(t, want, k.String())
		require.Len(t, want, k.textLen())

		text, err := k.MarshalText()
		require.NoError(t, err)
		require.Equal(t, want, string(text))

		appended, err := k.AppendText([]byte("x:"))
		require.NoError(t, err)
		require.Equal(t, "x:"+want, string(appended))
	})

	t.Run("with directory", func(t *testing.T) {
		k := testKey()
		k.Directory = "run:01JXYZ"
		k.Key = "step:1"
		want := k.Tenant.String() + "/steps/run:01JXYZ/step:1"

		require.Equal(t, want, k.String())
		require.Len(t, want, k.textLen())

		text, err := k.MarshalText()
		require.NoError(t, err)
		require.Equal(t, want, string(text))

		appended, err := k.AppendText([]byte("x:"))
		require.NoError(t, err)
		require.Equal(t, "x:"+want, string(appended))
	})

	t.Run("max text len", func(t *testing.T) {
		k := Key{
			Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
			Namespace: strings.Repeat("n", MaxNamespaceLen),
			Directory: strings.Repeat("d", MaxDirectoryLen),
			Key:       strings.Repeat("k", MaxKeyLen),
		}
		require.NoError(t, k.Validate())
		require.Equal(t, MaxTextLen, k.textLen())
		require.Len(t, k.String(), MaxTextLen)

		var buf [MaxTextLen]byte
		out, err := k.AppendText(buf[:0])
		require.NoError(t, err)
		require.Len(t, out, MaxTextLen)
		require.Equal(t, k.String(), string(out))
	})
}

func TestKeyTextAllocs(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  Key
	}{
		{name: "without directory", key: testKey()},
		{
			name: "with directory",
			key: Key{
				Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
				Namespace: "steps",
				Directory: "run:01JXYZ",
				Key:       "step:1",
			},
		},
		{
			name: "max length",
			key: Key{
				Tenant:    domain.NewTenant(uuid.New(), uuid.New()),
				Namespace: strings.Repeat("n", MaxNamespaceLen),
				Directory: strings.Repeat("d", MaxDirectoryLen),
				Key:       strings.Repeat("k", MaxKeyLen),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.key
			require.Equal(t, 1.0, testing.AllocsPerRun(100, func() {
				_ = k.String()
			}))
			require.Equal(t, 1.0, testing.AllocsPerRun(100, func() {
				_, _ = k.MarshalText()
			}))

			var buf [MaxTextLen]byte
			require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
				_, _ = k.AppendText(buf[:0])
			}))
		})
	}
}

func BenchmarkKeyString(b *testing.B) {
	k := testKey()
	b.ReportAllocs()
	for b.Loop() {
		_ = k.String()
	}
}

func BenchmarkKeyAppendText(b *testing.B) {
	k := testKey()
	buf := make([]byte, 0, k.textLen())
	b.ReportAllocs()
	for b.Loop() {
		buf, _ = k.AppendText(buf[:0])
	}
}

func TestKeyValidate(t *testing.T) {
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	cases := []struct {
		name      string
		namespace string
		directory string
		key       string
		err       error
	}{
		{name: "ok", namespace: "steps", key: "step-1"},
		{name: "ok mixed", namespace: "Steps_v2", key: "A-b_9"},
		{name: "ok colon in key", namespace: "steps", key: "run:step:1"},
		{name: "ok with directory", namespace: "steps", directory: "dir-1_A:b", key: "step:1"},
		{name: "empty namespace", namespace: "", key: "k", err: ErrEmptyNamespace},
		{name: "empty key", namespace: "ns", key: "", err: ErrEmptyKey},
		{name: "colon in namespace", namespace: "a:b", key: "k", err: ErrInvalidNamespace},
		{name: "slash in namespace", namespace: "a/b", key: "k", err: ErrInvalidNamespace},
		{name: "nul in namespace", namespace: "a\x00b", key: "k", err: ErrInvalidNamespace},
		{name: "slash in directory", namespace: "ns", directory: "a/b", key: "k", err: ErrInvalidDirectory},
		{name: "nul in directory", namespace: "ns", directory: "a\x00b", key: "k", err: ErrInvalidDirectory},
		{name: "space in directory", namespace: "ns", directory: "a b", key: "k", err: ErrInvalidDirectory},
		{name: "dot in directory", namespace: "ns", directory: "a.b", key: "k", err: ErrInvalidDirectory},
		{name: "unicode in directory", namespace: "ns", directory: "é", key: "k", err: ErrInvalidDirectory},
		{name: "slash in key", namespace: "ns", key: "a/b", err: ErrInvalidKey},
		{name: "nul in key", namespace: "ns", key: "a\x00b", err: ErrInvalidKey},
		{name: "space in key", namespace: "ns", key: "a b", err: ErrInvalidKey},
		{name: "dot in key", namespace: "ns", key: "a.b", err: ErrInvalidKey},
		{name: "unicode in key", namespace: "ns", key: "é", err: ErrInvalidKey},
		{
			name:      "max len",
			namespace: strings.Repeat("n", MaxNamespaceLen),
			directory: strings.Repeat("d", MaxDirectoryLen),
			key:       strings.Repeat("k", MaxKeyLen),
		},
		{name: "namespace too long", namespace: strings.Repeat("n", MaxNamespaceLen+1), key: "k", err: ErrNamespaceTooLong},
		{name: "directory too long", namespace: "ns", directory: strings.Repeat("d", MaxDirectoryLen+1), key: "k", err: ErrDirectoryTooLong},
		{name: "key too long", namespace: "ns", key: strings.Repeat("k", MaxKeyLen+1), err: ErrKeyTooLong},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := Key{
				Tenant:    tenant,
				Namespace: c.namespace,
				Directory: c.directory,
				Key:       c.key,
			}
			err := k.Validate()
			if c.err == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, c.err)
		})
	}

	k := testKey()
	k.Directory = "run:01JXYZ"
	require.Equal(t, 0.0, testing.AllocsPerRun(100, func() {
		_ = k.Validate()
	}))
}

func TestValidateDirectory(t *testing.T) {
	cases := []struct {
		name      string
		namespace string
		directory string
		err       error
	}{
		{name: "ok", namespace: "steps", directory: "run:01JXYZ_a-1"},
		{name: "max len", namespace: strings.Repeat("n", MaxNamespaceLen), directory: strings.Repeat("d", MaxDirectoryLen)},
		{name: "empty namespace", namespace: "", directory: "dir", err: ErrEmptyNamespace},
		{name: "namespace too long", namespace: strings.Repeat("n", MaxNamespaceLen+1), directory: "dir", err: ErrNamespaceTooLong},
		{name: "colon in namespace", namespace: "a:b", directory: "dir", err: ErrInvalidNamespace},
		{name: "slash in namespace", namespace: "a/b", directory: "dir", err: ErrInvalidNamespace},
		{name: "nul in namespace", namespace: "a\x00b", directory: "dir", err: ErrInvalidNamespace},
		{name: "empty directory", namespace: "ns", directory: "", err: ErrEmptyDirectory},
		{name: "directory too long", namespace: "ns", directory: strings.Repeat("d", MaxDirectoryLen+1), err: ErrDirectoryTooLong},
		{name: "slash in directory", namespace: "ns", directory: "a/b", err: ErrInvalidDirectory},
		{name: "nul in directory", namespace: "ns", directory: "a\x00b", err: ErrInvalidDirectory},
		{name: "space in directory", namespace: "ns", directory: "a b", err: ErrInvalidDirectory},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateDirectory(c.namespace, c.directory)
			if c.err == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, c.err)
		})
	}
}

func TestValidateRangeBound(t *testing.T) {
	for _, valid := range []string{"", "a", "step:1_a-Z", strings.Repeat("k", MaxKeyLen)} {
		require.True(t, ValidateRangeBound(valid), valid)
	}
	for _, invalid := range []string{"a/b", "a\x00b", "a b", "a.b", "é", strings.Repeat("k", MaxKeyLen+1)} {
		require.False(t, ValidateRangeBound(invalid), invalid)
	}
}

func TestRangeReqValidate(t *testing.T) {
	tenant := domain.NewTenant(uuid.New(), uuid.New())
	base := func() RangeReq {
		return RangeReq{
			Tenant:    tenant,
			Namespace: "steps",
			Directory: "run:01JXYZ",
		}
	}

	cases := []struct {
		name string
		mod  func(*RangeReq)
		err  error
	}{
		{name: "minimal ok", mod: func(r *RangeReq) {}},
		{
			name: "all bounds and options ok",
			mod: func(r *RangeReq) {
				r.Prefix = "step:"
				r.Start = "step:001"
				r.End = "step:999"
				r.After = "step:010"
				r.Limit = MaxRangeLimit
				r.KeysOnly = true
				r.Reverse = true
			},
		},
		{
			name: "max length bounds ok",
			mod: func(r *RangeReq) {
				maxB := strings.Repeat("k", MaxKeyLen)
				r.Prefix = maxB
				r.Start = maxB
				r.End = maxB
				r.After = maxB
			},
		},
		{name: "empty namespace", mod: func(r *RangeReq) { r.Namespace = "" }, err: ErrEmptyNamespace},
		{name: "namespace too long", mod: func(r *RangeReq) { r.Namespace = strings.Repeat("n", MaxNamespaceLen+1) }, err: ErrNamespaceTooLong},
		{name: "colon in namespace", mod: func(r *RangeReq) { r.Namespace = "a:b" }, err: ErrInvalidNamespace},
		{name: "empty directory", mod: func(r *RangeReq) { r.Directory = "" }, err: ErrEmptyDirectory},
		{name: "directory too long", mod: func(r *RangeReq) { r.Directory = strings.Repeat("d", MaxDirectoryLen+1) }, err: ErrDirectoryTooLong},
		{name: "slash in directory", mod: func(r *RangeReq) { r.Directory = "a/b" }, err: ErrInvalidDirectory},
		{name: "nul in directory", mod: func(r *RangeReq) { r.Directory = "a\x00b" }, err: ErrInvalidDirectory},
		{name: "negative limit", mod: func(r *RangeReq) { r.Limit = -1 }, err: ErrInvalidRange},
		{name: "invalid prefix slash", mod: func(r *RangeReq) { r.Prefix = "a/b" }, err: ErrInvalidRange},
		{name: "invalid prefix nul", mod: func(r *RangeReq) { r.Prefix = "a\x00b" }, err: ErrInvalidRange},
		{name: "prefix too long", mod: func(r *RangeReq) { r.Prefix = strings.Repeat("p", MaxKeyLen+1) }, err: ErrInvalidRange},
		{name: "invalid start", mod: func(r *RangeReq) { r.Start = "a b" }, err: ErrInvalidRange},
		{name: "start too long", mod: func(r *RangeReq) { r.Start = strings.Repeat("s", MaxKeyLen+1) }, err: ErrInvalidRange},
		{name: "invalid end", mod: func(r *RangeReq) { r.End = "a/b" }, err: ErrInvalidRange},
		{name: "end too long", mod: func(r *RangeReq) { r.End = strings.Repeat("e", MaxKeyLen+1) }, err: ErrInvalidRange},
		{name: "invalid after", mod: func(r *RangeReq) { r.After = "a\x00b" }, err: ErrInvalidRange},
		{name: "after too long", mod: func(r *RangeReq) { r.After = strings.Repeat("a", MaxKeyLen+1) }, err: ErrInvalidRange},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := base()
			c.mod(&r)
			err := r.Validate()
			if c.err == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, c.err)
		})
	}
}

func TestApplyOptions(t *testing.T) {
	o := ApplyOptions()
	require.Nil(t, o.Expected)
	require.Nil(t, o.ExpectedExpiresAt)
	require.Zero(t, o.TTL)
	require.True(t, o.ExpiresAt.IsZero())

	exp := time.Now().Add(time.Hour).UTC()
	o = ApplyOptions(WithExpected(0), WithTTL(time.Minute), WithExpiresAt(exp), WithExpectedExpiresAt(exp))
	require.NotNil(t, o.Expected)
	require.Equal(t, int64(0), *o.Expected)
	require.Equal(t, time.Minute, o.TTL)
	require.True(t, exp.Equal(o.ExpiresAt))
	require.NotNil(t, o.ExpectedExpiresAt)
	require.True(t, exp.Equal(*o.ExpectedExpiresAt))

	o = ApplyOptions(WithExpected(3), WithExpected(7))
	require.Equal(t, int64(7), *o.Expected)

	o = ApplyOptions()
	require.Zero(t, o.MaxItems)
	require.Zero(t, o.MaxBytes)
	o = ApplyOptions(WithMaxItems(5), WithMaxBytes(1024))
	require.Equal(t, 5, o.MaxItems)
	require.Equal(t, int64(1024), o.MaxBytes)
}

func TestValidateItemID(t *testing.T) {
	for _, id := range []string{"a", "item-1", "A_b-9", strings.Repeat("x", MaxPartLen)} {
		require.NoError(t, ValidateItemID(id), id)
	}
	for _, id := range []string{"", "a/b", "a\x00b", "a:b", "#seq", "a b", "ü", strings.Repeat("x", MaxPartLen+1)} {
		require.ErrorIs(t, ValidateItemID(id), ErrInvalidItemID, id)
	}
}
