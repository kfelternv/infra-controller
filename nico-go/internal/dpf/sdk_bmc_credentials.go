package dpf

import (
	"bytes"
	"context"
	"fmt"
)

// BmcCredentialSecretName is bmc_credential_secret_name
// (sdk/bmc_credentials.rs:83): the Secret of a device's confirmed credential
// version, or of its retained initial credential (nil).
func BmcCredentialSecretName(deviceID string, version *uint32) string {
	if version != nil {
		return fmt.Sprintf("%s-v%d", deviceID, *version)
	}
	return deviceID + "-initial"
}

// validatePerDeviceSecretName is validate_per_device_secret_name
// (sdk/bmc_credentials.rs:90).
func validatePerDeviceSecretName(secretName string) error {
	if secretName == "" || secretName == SharedBmcSecretName {
		return InvalidState("a per-device BMC credential Secret name is required")
	}
	return nil
}

// checkRegistrationCredential is check_registration_credential
// (sdk/bmc_credentials.rs:99).
func checkRegistrationCredential(device *DPUDevice, requested *string) error {
	if requested == nil {
		return nil
	}
	if device.Spec.BmcCredentialSecretName == nil || *device.Spec.BmcCredentialSecretName != *requested {
		return InvalidState("existing DPUDevice has a different BMC credential reference")
	}
	return nil
}

func bmcCredentialVersionLabelValue(version *uint32) string {
	if version != nil {
		return fmt.Sprintf("%d", *version)
	}
	return "initial"
}

// newBmcCredentialSecret is DpfSdk::new_bmc_credential_secret
// (sdk/bmc_credentials.rs:112).
func (s *SDK) newBmcCredentialSecret(deviceID string, version *uint32, password string) *Secret {
	immutable := true
	return &Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		Metadata: ObjectMeta{
			Name:      BmcCredentialSecretName(deviceID, version),
			Namespace: s.namespace,
			Labels: map[string]string{
				bmcCredentialDeviceLabel:  deviceID,
				bmcCredentialVersionLabel: bmcCredentialVersionLabelValue(version),
			},
		},
		Type:      "Opaque",
		Immutable: &immutable,
		Data:      map[string][]byte{"password": []byte(password)},
	}
}

func (s *SDK) getSecret(ctx context.Context, name string) (*Secret, error) {
	secret := &Secret{}
	found, err := s.client.Get(ctx, ResourceSecret, s.namespace, name, secret)
	if err != nil || !found {
		return nil, KubeError(err)
	}
	return secret, nil
}

// EnsureBmcCredentialSecret is DpfSdk::ensure_bmc_credential_secret
// (sdk/bmc_credentials.rs:165): create an immutable per-device Secret or
// verify the identical result of an earlier attempt.
func (s *SDK) EnsureBmcCredentialSecret(ctx context.Context, deviceID string, version *uint32, password string) (string, error) {
	if deviceID == "" || password == "" {
		return "", InvalidState("DPU identity and BMC password must be nonempty")
	}
	name := BmcCredentialSecretName(deviceID, version)
	versionLabel := bmcCredentialVersionLabelValue(version)
	secret, err := s.getSecret(ctx, name)
	if err != nil {
		return "", err
	}
	if secret == nil {
		desired := s.newBmcCredentialSecret(deviceID, version, password)
		if err := s.client.Create(ctx, ResourceSecret, s.namespace, desired, nil); err != nil {
			if apiErr, ok := asAPIError(err); !ok || !apiErr.IsAlreadyExists() {
				return "", KubeError(err)
			}
		}
		if secret, err = s.getSecret(ctx, name); err != nil {
			return "", err
		}
		if secret == nil {
			return "", NotFound("Secret", name)
		}
	}
	owned := secret.Metadata.Labels[bmcCredentialDeviceLabel] == deviceID
	if _, ok := secret.Metadata.Labels[bmcCredentialDeviceLabel]; !ok {
		owned = false
	}
	stored, hasPassword := secret.Data["password"]
	samePassword := hasPassword && bytes.Equal(stored, []byte(password))
	storedVersion, hasVersion := secret.Metadata.Labels[bmcCredentialVersionLabel]
	if !owned || !samePassword || !hasVersion || storedVersion != versionLabel ||
		secret.Type != "Opaque" || secret.Immutable == nil || !*secret.Immutable ||
		secret.Metadata.DeletionTimestamp != nil {
		return "", InvalidState(fmt.Sprintf(
			"BMC credential Secret %s does not match the requested immutable credential", name))
	}
	return name, nil
}
