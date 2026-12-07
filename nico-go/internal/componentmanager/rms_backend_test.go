package componentmanager

import (
	"context"
	"errors"
	"math"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NVIDIA/infra-controller/nico-go/internal/rms"
)

func strp(s string) *string { return &s }

// fakeRms answers GetJobStatus only; every other call fails the test by
// panicking on the nil embedded interface.
type fakeRms struct {
	rms.API
	jobs    []rms.JobStatus
	err     error
	request *rms.GetJobStatusRequest
}

func (f *fakeRms) GetJobStatus(_ context.Context, request *rms.GetJobStatusRequest) (*rms.GetJobStatusResponse, error) {
	f.request = request
	if f.err != nil {
		return nil, f.err
	}
	return &rms.GetJobStatusResponse{JobStates: f.jobs}, nil
}

func job(id string, parent *string, state int32) rms.JobStatus {
	return rms.JobStatus{JobID: id, ParentJobID: parent, ExecutionState: state}
}

func TestNodeIdentityForProfile(t *testing.T) {
	profile := RmsRackProfile{
		ProductFamily: strp("GB200"),
		Attributes:    map[string]string{"rack": "r", "shared": "rack"},
		Switch:        RmsCapability{Vendor: strp(" NVIDIA "), Attributes: map[string]string{"shared": "switch", "role": "overridden"}},
		PowerShelf:    RmsCapability{Vendor: strp("Lite-On")},
	}

	identity, err := nodeIdentityForProfile(profile, rmsRoleSwitch)
	if err != nil {
		t.Fatal(err)
	}
	if identity.legacyNodeType == nil || *identity.legacyNodeType != rms.NodeTypeSwitchGb200Nvidia {
		t.Fatalf("legacy node type = %v", identity.legacyNodeType)
	}
	want := map[string]string{"rack": "r", "shared": "switch", "role": "switch", "vendor": "NVIDIA", "product_family": "GB200"}
	if len(identity.nodeDescriptor) != len(want) {
		t.Fatalf("descriptor = %v", identity.nodeDescriptor)
	}
	for key, value := range want {
		if identity.nodeDescriptor[key] != value {
			t.Errorf("descriptor[%q] = %q, want %q", key, identity.nodeDescriptor[key], value)
		}
	}

	// "Lite-On" normalizes to the liteon legacy type.
	identity, err = nodeIdentityForProfile(profile, rmsRolePowerShelf)
	if err != nil {
		t.Fatal(err)
	}
	if identity.legacyNodeType == nil || *identity.legacyNodeType != rms.NodeTypePowershelfGb200Liteon {
		t.Fatalf("power shelf legacy node type = %v", identity.legacyNodeType)
	}

	// No compute vendor in the profile.
	if _, err = nodeIdentityForProfile(profile, rmsRoleCompute); err == nil || err.Error() != "rack profile does not identify an RMS compute vendor" {
		t.Fatalf("compute error = %v", err)
	}
	if _, err = nodeIdentityForProfile(RmsRackProfile{}, rmsRoleSwitch); err == nil || err.Error() != "rack profile does not identify an RMS product family" {
		t.Fatalf("family error = %v", err)
	}

	// An unknown family and vendor pair keeps the descriptor and has no
	// legacy type.
	identity, err = nodeIdentityForProfile(RmsRackProfile{ProductFamily: strp("new"), Switch: RmsCapability{Vendor: strp("acme")}}, rmsRoleSwitch)
	if err != nil || identity.legacyNodeType != nil {
		t.Fatalf("unknown pair: type=%v err=%v", identity.legacyNodeType, err)
	}
}

func TestClassifyRmsSwitchSlotAndTray(t *testing.T) {
	if _, _, text := classifyRmsSwitchSlotAndTray(nil); text == nil || *text != "RMS returned no device info" {
		t.Fatalf("nil details: %v", text)
	}
	slot, tray := uint32(3), uint32(7)
	gotSlot, gotTray, text := classifyRmsSwitchSlotAndTray(&rms.NodeDeviceInfo{SlotNumber: &slot, TrayIndex: &tray})
	if text != nil || gotSlot == nil || *gotSlot != 3 || gotTray == nil || *gotTray != 7 {
		t.Fatalf("in range: %v %v %v", gotSlot, gotTray, text)
	}
	big := uint32(math.MaxInt32) + 1
	gotSlot, gotTray, text = classifyRmsSwitchSlotAndTray(&rms.NodeDeviceInfo{SlotNumber: &big, TrayIndex: &tray})
	if text == nil || *text != "RMS returned slot_number outside the supported range" || gotSlot != nil || gotTray == nil {
		t.Fatalf("slot out of range: %v %v %v", gotSlot, gotTray, text)
	}
	_, _, text = classifyRmsSwitchSlotAndTray(&rms.NodeDeviceInfo{SlotNumber: &big, TrayIndex: &big})
	if text == nil || *text != "RMS returned slot_number and tray_index outside the supported range" {
		t.Fatalf("both out of range: %v", text)
	}
	gotSlot, gotTray, text = classifyRmsSwitchSlotAndTray(&rms.NodeDeviceInfo{})
	if text != nil || gotSlot != nil || gotTray != nil {
		t.Fatalf("absent: %v %v %v", gotSlot, gotTray, text)
	}
}

func TestSummarizePasswordRotationJobs(t *testing.T) {
	parent := strp("p")
	cases := []struct {
		name string
		jobs []rms.JobStatus
		want SwitchPasswordRotationState
	}{
		{"no related job", []rms.JobStatus{job("other", nil, rms.JobExecutionStateCompleted)}, PasswordRotationNotFound},
		{"all completed", []rms.JobStatus{job("p", nil, rms.JobExecutionStateCompleted), job("c", parent, rms.JobExecutionStateCompleted)}, PasswordRotationCompleted},
		{"child running", []rms.JobStatus{job("p", nil, rms.JobExecutionStateCompleted), job("c", parent, rms.JobExecutionStateRunning)}, PasswordRotationPending},
		{"parent queued", []rms.JobStatus{job("p", nil, rms.JobExecutionStateQueued)}, PasswordRotationPending},
		{"child failed wins over running parent", []rms.JobStatus{job("p", nil, rms.JobExecutionStateRunning), job("c", parent, rms.JobExecutionStateFailed)}, PasswordRotationFailed},
		{"parent failed", []rms.JobStatus{job("p", nil, rms.JobExecutionStateFailed), job("c", parent, rms.JobExecutionStateCompleted)}, PasswordRotationFailed},
		{"unknown state", []rms.JobStatus{job("p", nil, 99)}, PasswordRotationUnknown},
		{"unrelated failure ignored", []rms.JobStatus{job("p", nil, rms.JobExecutionStateCompleted), job("x", strp("other"), rms.JobExecutionStateFailed)}, PasswordRotationCompleted},
	}
	for _, tc := range cases {
		if got := summarizePasswordRotationJobs("p", tc.jobs); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestGetSwitchPasswordRotationJobStatus(t *testing.T) {
	ctx := context.Background()

	if _, err := rmsGetSwitchPasswordRotationJobStatus(ctx, &fakeRms{}, ""); err == nil {
		t.Fatal("empty job id accepted")
	} else if kind, _ := KindOf(err); kind != ErrInvalidArgument {
		t.Fatalf("empty job id: %v", err)
	}

	fake := &fakeRms{jobs: []rms.JobStatus{job("j", nil, rms.JobExecutionStateCompleted)}}
	state, err := rmsGetSwitchPasswordRotationJobStatus(ctx, fake, "j")
	if err != nil || state != PasswordRotationCompleted {
		t.Fatalf("completed: %s %v", state, err)
	}
	if fake.request.JobID != "j" || !fake.request.IncludeChildJobStates {
		t.Fatalf("request = %+v", fake.request)
	}

	statusErr := func(code codes.Code) error { return &rms.Error{Status: status.New(code, "x")} }

	state, err = rmsGetSwitchPasswordRotationJobStatus(ctx, &fakeRms{err: statusErr(codes.NotFound)}, "j")
	if err != nil || state != PasswordRotationNotFound {
		t.Fatalf("not found: %s %v", state, err)
	}
	for code, want := range map[codes.Code]ErrorKind{
		codes.InvalidArgument:  ErrInvalidArgument,
		codes.Unimplemented:    ErrUnsupported,
		codes.Unavailable:      ErrUnavailable,
		codes.DeadlineExceeded: ErrUnavailable,
		codes.Internal:         ErrInternal,
	} {
		_, err = rmsGetSwitchPasswordRotationJobStatus(ctx, &fakeRms{err: statusErr(code)}, "j")
		if kind, ok := KindOf(err); !ok || kind != want {
			t.Errorf("%s: %v", code, err)
		}
	}
	_, err = rmsGetSwitchPasswordRotationJobStatus(ctx, &fakeRms{err: errors.New("boom")}, "j")
	if kind, ok := KindOf(err); !ok || kind != ErrInternal {
		t.Errorf("plain error: %v", err)
	}
}
