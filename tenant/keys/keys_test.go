package keys_test

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/weftbase/weftbase/events"
	"github.com/weftbase/weftbase/store"
	"github.com/weftbase/weftbase/store/sqlite"
	"github.com/weftbase/weftbase/tenant"
	"github.com/weftbase/weftbase/tenant/keys"
)

func service(t *testing.T) (*keys.Service, *events.Log) {
	t.Helper()
	db, err := sqlite.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	l := events.New(db)
	return keys.New(db, l), l
}

func TestMintVerifyRevoke(t *testing.T) {
	ctx := context.Background()
	svc, l := service(t)
	k, secret, err := svc.Mint(ctx, tenant.Default(), keys.Secret, "dev", events.System)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "wb_sk_test_") || !strings.HasPrefix(secret, k.Prefix) {
		t.Fatalf("secret %q prefix %q", secret, k.Prefix)
	}
	got, err := svc.Verify(ctx, secret)
	if err != nil || got.ID != k.ID {
		t.Fatalf("verify: %+v %v", got, err)
	}
	if _, err := svc.Verify(ctx, secret+"x"); !errors.Is(err, keys.ErrInvalid) {
		t.Fatalf("a wrong secret verified: %v", err)
	}
	if err := svc.Revoke(ctx, tenant.Default(), k.ID, events.System); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Verify(ctx, secret); !errors.Is(err, keys.ErrInvalid) {
		t.Fatalf("a revoked key verified: %v", err)
	}
	evs, _ := l.List(ctx, events.ForScope(tenant.Default(), false), 0, 10)
	if len(evs) != 2 || evs[0].Type != events.KeyMinted || evs[1].Type != events.KeyRevoked || !evs[0].Audited {
		t.Fatalf("events %+v", evs)
	}
}

func TestRevokeOtherEnvIsNotFound(t *testing.T) {
	ctx := context.Background()
	svc, _ := service(t)
	k, _, _ := svc.Mint(ctx, tenant.Default(), keys.Secret, "dev", events.System)
	live, _ := tenant.NewScope(tenant.DefaultProject, "live", tenant.ProjectTenant)
	if err := svc.Revoke(ctx, live, k.ID, events.System); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	ctx := context.Background()
	svc, _ := service(t)
	const secret = "wb_sk_test_abcdefghijklmnopqrstuvwxyz234567"
	a, err := svc.Import(ctx, tenant.Default(), "bootstrap", secret, events.System)
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.Import(ctx, tenant.Default(), "bootstrap", secret, events.System)
	if err != nil || a.ID != b.ID {
		t.Fatalf("second import %+v %v", b, err)
	}
	if _, _, ok := keys.Parse("wb_xx_test_abc"); ok {
		t.Fatal("parsed an unknown kind")
	}
}

// Names gives a scope the names of the keys it covers, revoked ones
// included; another tenant's, another project's and an id that is no key
// are left out.
func TestNamesAreOfKeysTheScopeCovers(t *testing.T) {
	ctx := context.Background()
	svc, _ := service(t)
	project := tenant.Default()
	acme, _ := project.Within("ten_acme")
	other, _ := project.Within("ten_other")
	live, _ := tenant.NewScope(tenant.DefaultProject, "live", tenant.ProjectTenant)
	ids := []string{"operator", "key_none"}
	mint := func(sc tenant.Scope, name string) string {
		k, _, err := svc.Mint(ctx, sc, keys.Secret, name, events.System)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, k.ID)
		return k.ID
	}
	ci, desk := mint(project, "ci"), mint(acme, "acme desk")
	if err := svc.Revoke(ctx, project, desk, events.System); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		scope tenant.Scope
		want  map[string]string
	}{
		{project, map[string]string{ci: "ci", desk: "acme desk"}},
		{acme, map[string]string{desk: "acme desk"}},
		{other, map[string]string{}},
		{live, map[string]string{}},
	} {
		if got, err := svc.Names(ctx, c.scope, ids); err != nil || !maps.Equal(got, c.want) {
			t.Errorf("%s: %v, %v; want %v", c.scope, got, err, c.want)
		}
	}
	if got, err := svc.Names(ctx, project, nil); err != nil || len(got) != 0 {
		t.Errorf("no ids: %v, %v", got, err)
	}
	if _, err := svc.Names(ctx, tenant.Scope{}, ids); !errors.Is(err, tenant.ErrZeroScope) {
		t.Errorf("the zero scope: %v", err)
	}
}
