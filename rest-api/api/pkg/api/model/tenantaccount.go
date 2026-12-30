// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	validationis "github.com/go-ozzo/ozzo-validation/v4/is"
	"github.com/google/uuid"

	cutil "github.com/NVIDIA/infra-controller/rest-api/common/pkg/util"
	cdbm "github.com/NVIDIA/infra-controller/rest-api/db/pkg/db/model"
)

const (
	// ErrTenantIDOrOrgRequired is returned when no tenant ID or tenant org is provided
	validationErrorTenantIDOrOrgRequired = "Either Tenant ID or Tenant Org must be specified"

	validationErrorDuplicateAccountCapability = "only one siteCapabilities entry with empty siteIds is allowed"
	validationErrorMissingAccountCapability   = "exactly one siteCapabilities entry with empty siteIds is required"
	validationErrorDuplicateSiteID            = "duplicate siteIds are not allowed across siteCapabilities entries"
	validationErrorMissingCapability          = "at least one capability must be specified"
	validationErrorCapabilityMissingDefault   = "capability is not present in the account-default entry"
)

var (
	// Time when the AccountNumber, SubscriptionID, and SubscriptionTier attributes will be deprecated
	accountNumberSubscriptionIDTierDeprecationTime = time.Date(2026, time.September, 10, 0, 0, 0, 0, time.UTC)

	tenantAccountDeprecations = []DeprecatedEntity{
		{
			OldValue:     "accountNumber",
			Type:         DeprecationTypeAttribute,
			TakeActionBy: accountNumberSubscriptionIDTierDeprecationTime,
		},
		{
			OldValue:     "subscriptionId",
			Type:         DeprecationTypeAttribute,
			TakeActionBy: accountNumberSubscriptionIDTierDeprecationTime,
		},
		{
			OldValue:     "subscriptionTier",
			Type:         DeprecationTypeAttribute,
			TakeActionBy: accountNumberSubscriptionIDTierDeprecationTime,
		},
	}
)

// APITenantAccountCreateRequest is the data structure to capture user request to create a new Tenant
type APITenantAccountCreateRequest struct {
	// InfrastructureProviderID is the ID of the infrastructureProvider in the org
	InfrastructureProviderID string `json:"infrastructureProviderId"`
	// TenantID is the ID of the tenant
	TenantID *string `json:"tenantId"`
	// TenantOrg is the org of the tenant
	TenantOrg *string `json:"tenantOrg"`
}

// Validate ensure the values passed in request are acceptable
func (tacr APITenantAccountCreateRequest) Validate() error {
	return validation.ValidateStruct(&tacr,
		validation.Field(&tacr.InfrastructureProviderID,
			validation.When(tacr.InfrastructureProviderID != "", validationis.UUID.Error(validationErrorInvalidUUID))),
		validation.Field(&tacr.TenantID,
			validation.When(tacr.TenantOrg == nil, validation.Required.Error(validationErrorTenantIDOrOrgRequired)),
			validationis.UUID.Error(validationErrorInvalidUUID)),
		validation.Field(&tacr.TenantOrg,
			validation.When(tacr.TenantID == nil, validation.Required.Error(validationErrorTenantIDOrOrgRequired)),
			validation.Length(2, 256).Error(validationErrorStringLength)),
	)
}

// APITenantAccountUpdateRequest is the data structure to capture user request to update a TenantAccount
type APITenantAccountUpdateRequest struct {
	// TenantContactID is the ID of the requesting user
	TenantContactID *string `json:"tenantContactId"`
	// SiteCapabilities replaces the provider-scoped capability configuration for the
	// TenantAccount. It is a pointer so an omitted payload (nil) is distinguishable
	// from a supplied-but-empty payload (non-nil, zero length), which is rejected.
	SiteCapabilities *APITenantAccountSiteCapabilitiesUpdateRequest `json:"siteCapabilities"`
}

// Validate ensure the values passed in request are acceptable
func (taur APITenantAccountUpdateRequest) Validate() error {
	return validation.ValidateStruct(&taur,
		validation.Field(&taur.TenantContactID,
			validationis.UUID.Error(validationErrorInvalidUUID)),
	)
}

// HasSiteCapabilities reports whether the request supplied a siteCapabilities replace
// payload at all. A supplied payload (including an explicit empty array) is considered
// present; only an omitted or JSON-null field is treated as absent.
func (taur APITenantAccountUpdateRequest) HasSiteCapabilities() bool {
	return taur.SiteCapabilities != nil
}

// APITenantAccountSiteCapability describes effective capability values for
// either the TenantAccount default or an explicit site list.
type APITenantAccountSiteCapability struct {
	SiteIDs                      []string `json:"siteIds"`
	TargetedInstanceCreation     bool     `json:"targetedInstanceCreation"`
	CrossTenantInterfaceCreation bool     `json:"crossTenantInterfaceCreation"`
	ViewEffectiveRoutingProfile  bool     `json:"viewEffectiveRoutingProfile"`
	CreateVpcRoutingProfile      bool     `json:"createVpcRoutingProfile"`
	UpdateVpcRoutingProfile      bool     `json:"updateVpcRoutingProfile"`
	BrowseRoutingProfiles        bool     `json:"browseRoutingProfiles"`
	UpdateTenantRoutingProfile   bool     `json:"updateTenantRoutingProfile"`
}

// APITenantAccountSiteCapabilityUpdate is the replace payload entry for Provider Admin
// capability updates. Each capability is optional so callers can replace one
// capability without changing the others.
type APITenantAccountSiteCapabilityUpdate struct {
	SiteIDs                      []string `json:"siteIds"`
	TargetedInstanceCreation     *bool    `json:"targetedInstanceCreation"`
	CrossTenantInterfaceCreation *bool    `json:"crossTenantInterfaceCreation"`
	ViewEffectiveRoutingProfile  *bool    `json:"viewEffectiveRoutingProfile"`
	CreateVpcRoutingProfile      *bool    `json:"createVpcRoutingProfile"`
	UpdateVpcRoutingProfile      *bool    `json:"updateVpcRoutingProfile"`
	BrowseRoutingProfiles        *bool    `json:"browseRoutingProfiles"`
	UpdateTenantRoutingProfile   *bool    `json:"updateTenantRoutingProfile"`
}

// ToTenantAccountConfig applies the validated account defaults and their Site
// overrides. Site-specific routing settings never create a TenantSite.
func (c APITenantAccountSiteCapabilityUpdate) ToTenantAccountConfig(current cdbm.TenantAccountConfig, sites map[uuid.UUID]APITenantAccountSiteCapabilityUpdate) cdbm.TenantAccountConfig {
	next := current
	if c.TargetedInstanceCreation != nil {
		next.TargetedInstanceCreation = *c.TargetedInstanceCreation
	}
	if c.CrossTenantInterfaceCreation != nil {
		next.CrossTenantInterfaceCreation = *c.CrossTenantInterfaceCreation
	}
	if !c.hasRoutingSettings() {
		return next
	}

	next.TenantRoutingConfig = c.overlayRoutingSettings(current.TenantRoutingConfig)

	// Rebuild the replaced settings across both old and new Site IDs. Sending
	// an empty object is necessary to replace the last stored override.
	next.RoutingSiteOverrides = make(map[uuid.UUID]cdbm.TenantRoutingConfig)
	for id, previous := range current.RoutingSiteOverrides {
		// Remove the previous values only for permissions replaced by this request.
		if c.ViewEffectiveRoutingProfile != nil {
			previous.ViewEffectiveRoutingProfile = nil
		}
		if c.CreateVpcRoutingProfile != nil {
			previous.CreateVpcRoutingProfile = nil
		}
		if c.UpdateVpcRoutingProfile != nil {
			previous.UpdateVpcRoutingProfile = nil
		}
		if c.BrowseRoutingProfiles != nil {
			previous.BrowseRoutingProfiles = nil
		}
		if c.UpdateTenantRoutingProfile != nil {
			previous.UpdateTenantRoutingProfile = nil
		}
		if !previous.IsEmpty() {
			next.RoutingSiteOverrides[id] = previous
		}
	}
	for id, site := range sites {
		if !site.hasRoutingSettings() {
			continue
		}
		next.RoutingSiteOverrides[id] = site.overlayRoutingSettings(next.RoutingSiteOverrides[id])
	}
	return next
}

func (c APITenantAccountSiteCapabilityUpdate) overlayRoutingSettings(current cdbm.TenantRoutingConfig) cdbm.TenantRoutingConfig {
	return cdbm.TenantRoutingConfig{
		ViewEffectiveRoutingProfile: cmp.Or(c.ViewEffectiveRoutingProfile, current.ViewEffectiveRoutingProfile),
		CreateVpcRoutingProfile:     cmp.Or(c.CreateVpcRoutingProfile, current.CreateVpcRoutingProfile),
		UpdateVpcRoutingProfile:     cmp.Or(c.UpdateVpcRoutingProfile, current.UpdateVpcRoutingProfile),
		BrowseRoutingProfiles:       cmp.Or(c.BrowseRoutingProfiles, current.BrowseRoutingProfiles),
		UpdateTenantRoutingProfile:  cmp.Or(c.UpdateTenantRoutingProfile, current.UpdateTenantRoutingProfile),
	}
}

func (c APITenantAccountSiteCapabilityUpdate) hasRoutingSettings() bool {
	return c.ViewEffectiveRoutingProfile != nil || c.CreateVpcRoutingProfile != nil ||
		c.UpdateVpcRoutingProfile != nil || c.BrowseRoutingProfiles != nil || c.UpdateTenantRoutingProfile != nil
}

// APITenantAccountSiteCapabilitiesUpdateRequest is the replace payload for Provider Admin
// capability updates on a TenantAccount.
type APITenantAccountSiteCapabilitiesUpdateRequest []APITenantAccountSiteCapabilityUpdate

// Validate ensures the replace payload is structurally valid.
func (caps APITenantAccountSiteCapabilitiesUpdateRequest) Validate() error {
	if len(caps) == 0 {
		return validation.Errors{"siteCapabilities": errors.New("siteCapabilities must contain at least one entry")}
	}

	accountCapabilityCount := 0
	accountCapabilityIndex := -1
	seenSiteIDs := map[string]struct{}{}

	for i, cap := range caps {
		prefix := fmt.Sprintf("[%d]", i)
		err := validation.ValidateStruct(&cap,
			validation.Field(&cap.SiteIDs,
				validation.Each(validationis.UUID.Error(validationErrorInvalidUUID)),
			),
		)
		if err != nil {
			return validation.Errors{prefix: err}
		}
		if cap.TargetedInstanceCreation == nil && cap.CrossTenantInterfaceCreation == nil && !cap.hasRoutingSettings() {
			return validation.Errors{prefix: errors.New(validationErrorMissingCapability)}
		}

		if len(cap.SiteIDs) == 0 {
			accountCapabilityCount++
			accountCapabilityIndex = i
		}

		for _, siteID := range cap.SiteIDs {
			// Normalize to the canonical UUID string so differently formatted
			// representations of the same Site (case, urn prefix) dedupe. The
			// values are already validated as UUIDs above, so parsing succeeds.
			parsed, perr := uuid.Parse(siteID)
			if perr != nil {
				return validation.Errors{prefix: errors.New(validationErrorInvalidUUID)}
			}
			key := parsed.String()
			if _, ok := seenSiteIDs[key]; ok {
				return validation.Errors{"siteCapabilities": errors.New(validationErrorDuplicateSiteID)}
			}
			seenSiteIDs[key] = struct{}{}
		}
	}

	if accountCapabilityCount == 0 {
		return validation.Errors{"siteCapabilities": errors.New(validationErrorMissingAccountCapability)}
	}
	if accountCapabilityCount > 1 {
		return validation.Errors{"siteCapabilities": errors.New(validationErrorDuplicateAccountCapability)}
	}

	accountCapability := caps[accountCapabilityIndex]
	for i, cap := range caps {
		if len(cap.SiteIDs) == 0 {
			continue
		}
		prefix := fmt.Sprintf("[%d]", i)
		for _, field := range []struct {
			name                     string
			override, accountDefault *bool
		}{
			{"targetedInstanceCreation", cap.TargetedInstanceCreation, accountCapability.TargetedInstanceCreation},
			{"crossTenantInterfaceCreation", cap.CrossTenantInterfaceCreation, accountCapability.CrossTenantInterfaceCreation},
			{"viewEffectiveRoutingProfile", cap.ViewEffectiveRoutingProfile, accountCapability.ViewEffectiveRoutingProfile},
			{"createVpcRoutingProfile", cap.CreateVpcRoutingProfile, accountCapability.CreateVpcRoutingProfile},
			{"updateVpcRoutingProfile", cap.UpdateVpcRoutingProfile, accountCapability.UpdateVpcRoutingProfile},
			{"browseRoutingProfiles", cap.BrowseRoutingProfiles, accountCapability.BrowseRoutingProfiles},
			{"updateTenantRoutingProfile", cap.UpdateTenantRoutingProfile, accountCapability.UpdateTenantRoutingProfile},
		} {
			if field.override != nil && field.accountDefault == nil {
				return validation.Errors{prefix: fmt.Errorf("%s: %s", validationErrorCapabilityMissingDefault, field.name)}
			}
		}
	}

	return nil
}

// APITenantAccount is the data structure to capture API representation of a TenantAccount
type APITenantAccount struct {
	// ID is the unique UUID v4 identifier for the TenantAccount
	ID string `json:"id"`
	// AccountNumber is the account number of the TenantAccount
	AccountNumberDeprecated *string `json:"accountNumber,omitempty"`
	// InfrastructureProviderID is the ID of the InfrastructureProvider
	InfrastructureProviderID string `json:"infrastructureProviderId"`
	// InfrastructureProvider is the summary of the InfrastructureProvider
	InfrastructureProvider *APIInfrastructureProviderSummary `json:"infrastructureProvider,omitempty"`
	// InfrastructureProviderOrg is the org of the InfrastructureProvider
	InfrastructureProviderOrg string `json:"infrastructureProviderOrg"`
	// SubscriptionID is the ID of the subscription
	SubscriptionIDDeprecated *string `json:"subscriptionId,omitempty"`
	// SubscriptionTier is the tier of the subscription
	SubscriptionTierDeprecated *string `json:"subscriptionTier,omitempty"`
	// TenantID is the ID of the Tenant
	TenantID *string `json:"tenantId"`
	// Tenant is the summary of the Tenant
	Tenant *APITenantSummary `json:"tenant,omitempty"`
	// TenantOrg is the org of the Tenant
	TenantOrg string `json:"tenantOrg"`
	// TenantContact is the the contact user for the tenant
	TenantContact *APIUser `json:"tenantContact"`
	// AllocationCount is the number of allocations for the TenantAccount
	AllocationCount int `json:"allocationCount"`
	// Status is the status of the TenantAccount
	Status string `json:"status"`
	// StatusHistory is the history of statuses for the TenantAccount
	StatusHistory []APIStatusDetail `json:"statusHistory"`
	// CreatedAt indicates the ISO datetime string for when the entity was created
	Created time.Time `json:"created"`
	// UpdatedAt indicates the ISO datetime string for when the entity was last updated
	Updated time.Time `json:"updated"`
	// Deprecations is the list of deprecations for the TenantAccount
	Deprecations []APIDeprecation `json:"deprecations,omitempty"`
	// SiteCapabilities describes effective account defaults and Site overrides.
	SiteCapabilities []APITenantAccountSiteCapability `json:"siteCapabilities"`
}

// APITenantAccountStats is a data structure to capture information about a TenantAccount stats at the API layer
type APITenantAccountStats struct {
	// Total is the total number of the TenantAccount object in NICo Cloud
	Total int `json:"total"`
	// Pending is the total number of pending TenantAccount object in NICo Cloud
	Pending int `json:"pending"`
	// Invited is the total number of provisioning TenantAccount object in NICo Cloud
	Invited int `json:"invited"`
	// Ready is the total number of ready TenantAccount object in NICo Cloud
	Ready int `json:"ready"`
	// Error is the total number of error TenantAccount object in NICo Cloud
	Error int `json:"error"`
}

// NewAPITenantAccount accepts a DB layer TenantAccount object returns an API layer object
func NewAPITenantAccount(dbta *cdbm.TenantAccount, dbsds []cdbm.StatusDetail, allocationCount int, tenantSites []cdbm.TenantSite) *APITenantAccount {
	apiTenantAccount := APITenantAccount{
		ID:                        dbta.ID.String(),
		InfrastructureProviderID:  dbta.InfrastructureProviderID.String(),
		InfrastructureProviderOrg: dbta.InfrastructureProviderOrg,
		TenantOrg:                 dbta.TenantOrg,
		AllocationCount:           allocationCount,
		Status:                    dbta.Status,
		Created:                   dbta.Created,
		Updated:                   dbta.Updated,
	}

	if dbta.TenantID != nil {
		apiTenantAccount.TenantID = cutil.GetPtr(dbta.TenantID.String())
	}

	if dbta.TenantContact != nil {
		apiTenantAccount.TenantContact = NewAPIUserFromDBUser(*dbta.TenantContact)
	}

	if dbta.InfrastructureProvider != nil {
		apiTenantAccount.InfrastructureProvider = NewAPIInfrastructureProviderSummary(dbta.InfrastructureProvider)
	}

	if dbta.Tenant != nil {
		apiTenantAccount.Tenant = NewAPITenantSummary(dbta.Tenant)
	}

	apiTenantAccount.StatusHistory = []APIStatusDetail{}
	for _, dbsd := range dbsds {
		apiTenantAccount.StatusHistory = append(apiTenantAccount.StatusHistory, NewAPIStatusDetail(dbsd))
	}

	if time.Now().Before(accountNumberSubscriptionIDTierDeprecationTime) {
		apiTenantAccount.AccountNumberDeprecated = cutil.GetPtr(dbta.AccountNumber)
		apiTenantAccount.SubscriptionIDDeprecated = dbta.SubscriptionID
		apiTenantAccount.SubscriptionTierDeprecated = dbta.SubscriptionTier
	}

	for _, deprecation := range tenantAccountDeprecations {
		apiTenantAccount.Deprecations = append(apiTenantAccount.Deprecations, NewAPIDeprecation(deprecation))
	}

	// Group by effective values. Equal settings may come from distinct stored
	// pointers or from falling back to the targeted Instance creation capability.
	type capabilities struct {
		TargetedInstanceCreation     bool
		CrossTenantInterfaceCreation bool
		cdbm.TenantRoutingPermissions
	}
	siteCapability := func(values capabilities, siteIDs []string) APITenantAccountSiteCapability {
		return APITenantAccountSiteCapability{
			SiteIDs:                      siteIDs,
			TargetedInstanceCreation:     values.TargetedInstanceCreation,
			CrossTenantInterfaceCreation: values.CrossTenantInterfaceCreation,
			ViewEffectiveRoutingProfile:  values.ViewEffectiveRoutingProfile,
			CreateVpcRoutingProfile:      values.CreateVpcRoutingProfile,
			UpdateVpcRoutingProfile:      values.UpdateVpcRoutingProfile,
			BrowseRoutingProfiles:        values.BrowseRoutingProfiles,
			UpdateTenantRoutingProfile:   values.UpdateTenantRoutingProfile,
		}
	}
	accountDefault := capabilities{
		TargetedInstanceCreation:     dbta.Config.TargetedInstanceCreation,
		CrossTenantInterfaceCreation: dbta.Config.CrossTenantInterfaceCreation,
		TenantRoutingPermissions:     dbta.Config.RoutingPermissions(uuid.Nil, nil),
	}
	caps := []APITenantAccountSiteCapability{siteCapability(accountDefault, []string{})}

	if dbta.TenantID != nil {
		// Routing overrides are stored on the account, so an owned Site can
		// have routing settings without having a TenantSite association.
		siteConfigs := make(map[uuid.UUID]cdbm.TenantSiteConfig, len(dbta.Config.RoutingSiteOverrides))
		for id := range dbta.Config.RoutingSiteOverrides {
			siteConfigs[id] = cdbm.TenantSiteConfig{}
		}
		for _, ts := range tenantSites {
			if ts.Site == nil || ts.Site.InfrastructureProviderID != dbta.InfrastructureProviderID {
				delete(siteConfigs, ts.SiteID)
				continue
			}
			siteConfigs[ts.SiteID] = ts.Config
		}

		groupedSiteIDs := map[capabilities][]string{}
		for id, site := range siteConfigs {
			effective := accountDefault
			if site.TargetedInstanceCreation != nil {
				effective.TargetedInstanceCreation = *site.TargetedInstanceCreation
			}
			if site.CrossTenantInterfaceCreation != nil {
				effective.CrossTenantInterfaceCreation = *site.CrossTenantInterfaceCreation
			}
			effective.TenantRoutingPermissions = dbta.Config.RoutingPermissions(id, &site)
			if effective != accountDefault {
				groupedSiteIDs[effective] = append(groupedSiteIDs[effective], id.String())
			}
		}

		vectors := make([]capabilities, 0, len(groupedSiteIDs))
		for vector := range groupedSiteIDs {
			vectors = append(vectors, vector)
		}
		slices.SortFunc(vectors, func(a, b capabilities) int {
			for _, pair := range [][2]bool{
				{a.TargetedInstanceCreation, b.TargetedInstanceCreation},
				{a.CrossTenantInterfaceCreation, b.CrossTenantInterfaceCreation},
				{a.ViewEffectiveRoutingProfile, b.ViewEffectiveRoutingProfile},
				{a.CreateVpcRoutingProfile, b.CreateVpcRoutingProfile},
				{a.UpdateVpcRoutingProfile, b.UpdateVpcRoutingProfile},
				{a.BrowseRoutingProfiles, b.BrowseRoutingProfiles},
				{a.UpdateTenantRoutingProfile, b.UpdateTenantRoutingProfile},
			} {
				if pair[0] != pair[1] {
					if pair[0] {
						return 1
					}
					return -1
				}
			}
			return 0
		})

		for _, vector := range vectors {
			siteIDs := groupedSiteIDs[vector]
			slices.Sort(siteIDs)
			caps = append(caps, siteCapability(vector, siteIDs))
		}
	}

	apiTenantAccount.SiteCapabilities = caps

	return &apiTenantAccount
}
