package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/db"
	"github.com/NVIDIA/infra-controller/nico-go/internal/nettype"
	"github.com/NVIDIA/infra-controller/nico-go/internal/secrets"
	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// crotBackend is a component manager switch backend that only answers
// whether it supports password rotation.
type crotBackend bool

func (b crotBackend) SupportsPasswordRotation() bool { return bool(b) }

// crotServer returns a server on its own migrated database: the NVOS
// precondition reads every live switch, so the tests cannot share the
// package database with tests that leave switches behind.
func crotServer(t *testing.T) *Server {
	t.Helper()
	base := os.Getenv("NICO_GO_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("NICO_GO_TEST_DATABASE_URL is not set; start dev/ram-postgres.sh and point it there")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, base, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	name := "nico_go_core_crot_" + hex.EncodeToString(suffix[:])
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Open(ctx, u.String(), 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	dir := os.Getenv("NICO_GO_MIGRATIONS_DIR")
	if dir == "" {
		dir = "../../../crates/api-db/migrations"
	}
	if _, err := db.Migrate(ctx, pool, dir); err != nil {
		t.Fatal(err)
	}
	return New(pool, DefaultConfig())
}

func crotTarget(t *testing.T, s *Server, credentialType string) (version int32, reason *string, initiator string, found bool) {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		"SELECT target_version, request_meta->>'reason', (request_meta->'initiator')::text FROM sitewide_credential_rotation WHERE credential_type = $1::credential_rotation_type", credentialType)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, nil, "", false
	}
	var init *string
	if err := rows.Scan(&version, &reason, &init); err != nil {
		t.Fatal(err)
	}
	if init != nil {
		initiator = *init
	}
	return version, reason, initiator, true
}

// The checks rotate_credential makes before it reads or writes anything.
func TestRotateCredentialRejections(t *testing.T) {
	s := crotServer(t)
	ctx := context.Background()
	store := secrets.NewMemoryStore()
	nvos := pb.RotationCredentialType_ROTATION_NVOS

	for _, c := range []struct {
		name string
		deps CredentialRotationDeps
		req  *pb.RotateCredentialRequest
		code codes.Code
		msg  string
	}{
		{"unspecified family", CredentialRotationDeps{Credentials: store}, &pb.RotateCredentialRequest{},
			codes.InvalidArgument, "credential_type must be set to a specific rotation family"},
		{"unknown family", CredentialRotationDeps{Credentials: store}, &pb.RotateCredentialRequest{CredentialType: 99},
			codes.NotFound, "rotation_credential_type not found: 99"},
		{"nvos without component manager", CredentialRotationDeps{Credentials: store}, &pb.RotateCredentialRequest{CredentialType: nvos},
			codes.FailedPrecondition, "NVOS rotation requires component manager to be configured"},
		{"nvos backend without rotation", CredentialRotationDeps{Credentials: store, ComponentManager: crotBackend(false)}, &pb.RotateCredentialRequest{CredentialType: nvos},
			codes.FailedPrecondition, "NVOS rotation requires a component-manager switch backend that supports password rotation"},
		{"short password", CredentialRotationDeps{Credentials: store, ComponentManager: crotBackend(true)}, &pb.RotateCredentialRequest{CredentialType: nvos, Password: ptr("Ab1!")},
			codes.InvalidArgument, "password too short: 4 characters, minimum 16"},
		{"password without punctuation", CredentialRotationDeps{Credentials: store, ComponentManager: crotBackend(true)}, &pb.RotateCredentialRequest{CredentialType: nvos, Password: ptr("Abcdefghijk12345")},
			codes.InvalidArgument, "password is missing required character classes: punctuation"},
		{"family without a target", CredentialRotationDeps{Credentials: store}, &pb.RotateCredentialRequest{CredentialType: pb.RotationCredentialType_ROTATION_HOST_UEFI},
			codes.FailedPrecondition, "no site-wide rotation target exists for HostUefi"},
	} {
		s.SetCredentialRotation(c.deps)
		// The host UEFI row only: skip when a migration seeds that target.
		if c.name == "family without a target" {
			if _, _, _, found := crotTarget(t, s, "host_uefi"); found {
				continue
			}
		}
		_, err := s.RotateCredential(ctx, c.req)
		st, _ := status.FromError(err)
		if err == nil || st.Code() != c.code || st.Message() != c.msg {
			t.Errorf("%s: got %v, want %s %q", c.name, err, c.code, c.msg)
		}
	}
	if _, _, _, found := crotTarget(t, s, "nvos"); found {
		t.Error("a rejected NVOS rotation published a target")
	}
}

// The NVOS family from a site without a target: the credential source
// precondition, version zero through row absence, the stored secret, the
// request metadata, the woken switch, and the next version through the CAS.
func TestRotateCredentialNvos(t *testing.T) {
	s := crotServer(t)
	ctx := context.Background()
	store := secrets.NewMemoryStore()
	s.SetCredentialRotation(CredentialRotationDeps{Credentials: store, ComponentManager: crotBackend(true)})
	nvos := pb.RotationCredentialType_ROTATION_NVOS

	const bmcMAC = "02:C7:00:00:00:01"
	switchID := swpsTestSwitch(t, s, "CROT-SW-1", bmcMAC, nil)
	// A deleted switch needs no credential source and is not woken.
	deletedID := swpsTestSwitch(t, s, "CROT-SW-2", "02:C7:00:00:00:02", nil)
	swpsTestExec(t, s, "UPDATE switches SET deleted = now() WHERE id = $1", deletedID)

	// The expected switch has no NVOS credentials and the store has none.
	_, err := s.RotateCredential(ctx, &pb.RotateCredentialRequest{CredentialType: nvos})
	wantStatus(t, err, codes.FailedPrecondition,
		"NVOS rotation requires current credentials for all live switches; missing credential source for "+bmcMAC)
	if _, _, _, found := crotTarget(t, s, "nvos"); found {
		t.Fatal("the rejected rotation published a target")
	}

	mac, err := nettype.ParseMAC(bmcMAC)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetCredentials(ctx, secrets.SwitchNvosAdmin{BmcMacAddress: mac}, secrets.NewCredentials("admin", "factory")); err != nil {
		t.Fatal(err)
	}

	// Version zero, generated password.
	res, err := s.RotateCredential(ctx, &pb.RotateCredentialRequest{CredentialType: nvos, Reason: ptr("initial")})
	if err != nil {
		t.Fatal(err)
	}
	if res.CredentialType != nvos || res.TargetVersion != 0 || res.StartedAt == nil {
		t.Fatalf("result = %v", res)
	}
	version, reason, initiator, found := crotTarget(t, s, "nvos")
	if !found || version != 0 || reason == nil || *reason != "initial" || initiator != "[]" {
		t.Fatalf("target = %d %v %q %v", version, reason, initiator, found)
	}
	v0, err := store.GetCredentials(ctx, secrets.SwitchNvosSiteAdminForVersion(0))
	if err != nil || v0 == nil || v0.Username != "" || secrets.ValidatePasswordStrength(v0.Password) != nil {
		t.Fatalf("version 0 secret = %v, %v", v0, err)
	}
	var queued []string
	rows, err := s.db.QueryContext(ctx, "SELECT object_id FROM switch_controller_queued_objects ORDER BY object_id")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		queued = append(queued, id)
	}
	rows.Close()
	if len(queued) != 1 || queued[0] != switchID {
		t.Fatalf("queued switches = %v, want [%s]", queued, switchID)
	}

	// Version one, operator password, caller recorded.
	const password = "Abcdefghijk1234!"
	res, err = s.RotateCredential(WithCaller(ctx, Caller{HasAuthContext: true}),
		&pb.RotateCredentialRequest{CredentialType: nvos, Password: ptr(password)})
	if err != nil {
		t.Fatal(err)
	}
	if res.TargetVersion != 1 {
		t.Fatalf("second target version = %d", res.TargetVersion)
	}
	version, reason, initiator, _ = crotTarget(t, s, "nvos")
	if version != 1 || reason != nil || !strings.Contains(initiator, "trusted-certificate") {
		t.Fatalf("target = %d %v %q", version, reason, initiator)
	}
	v1, _ := store.GetCredentials(ctx, secrets.SwitchNvosSiteAdminForVersion(1))
	if v1 == nil || *v1 != secrets.NewCredentials("", password) {
		t.Fatalf("version 1 secret = %v", v1)
	}

	// A version slot already staged with another password is a conflict
	// for an operator password, and the target stays.
	if err := store.CreateCredentials(ctx, secrets.SwitchNvosSiteAdminForVersion(2), secrets.NewCredentials("", "Other-Password-12345!")); err != nil {
		t.Fatal(err)
	}
	_, err = s.RotateCredential(ctx, &pb.RotateCredentialRequest{CredentialType: nvos, Password: ptr(password)})
	wantStatus(t, err, codes.FailedPrecondition,
		"an object of type credential rotation was intended to be modified did not have the expected version rotate-to version 2 is already staged with a different password")
	if version, _, _, _ = crotTarget(t, s, "nvos"); version != 1 {
		t.Fatalf("target after conflict = %d", version)
	}

	// Without an operator password the staged slot is adopted.
	res, err = s.RotateCredential(ctx, &pb.RotateCredentialRequest{CredentialType: nvos})
	if err != nil || res.TargetVersion != 2 {
		t.Fatalf("adopting rotation = %v, %v", res, err)
	}
	v2, _ := store.GetCredentials(ctx, secrets.SwitchNvosSiteAdminForVersion(2))
	if v2 == nil || v2.Password != "Other-Password-12345!" {
		t.Fatalf("version 2 secret = %v", v2)
	}
}

// A family whose target a migration seeds advances by one and writes the
// family's versioned key.
func TestRotateCredentialDpuBmcService(t *testing.T) {
	s := crotServer(t)
	ctx := context.Background()
	store := secrets.NewMemoryStore()
	s.SetCredentialRotation(CredentialRotationDeps{Credentials: store})

	current, _, _, found := crotTarget(t, s, "dpu_bmc_service")
	if !found {
		t.Fatal("the migrations seed no dpu_bmc_service target")
	}
	res, err := s.RotateCredential(ctx, &pb.RotateCredentialRequest{CredentialType: pb.RotationCredentialType_ROTATION_DPU_BMC_SERVICE})
	if err != nil {
		t.Fatal(err)
	}
	if res.TargetVersion != uint32(current)+1 {
		t.Fatalf("target version = %d, want %d", res.TargetVersion, current+1)
	}
	key := secrets.BmcCredentials{CredentialType: secrets.SiteWideDpuBmcServiceVersioned{Version: res.TargetVersion}}
	if got, _ := store.GetCredentials(ctx, key); got == nil || got.Password == "" {
		t.Fatalf("secret at %s = %v", key.ToKeyStr(), got)
	}
	if version, _, _, _ := crotTarget(t, s, "dpu_bmc_service"); version != current+1 {
		t.Fatalf("stored target = %d", version)
	}
}
