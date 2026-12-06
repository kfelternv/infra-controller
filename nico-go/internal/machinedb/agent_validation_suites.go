package machinedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/NVIDIA/infra-controller/nico-go/internal/configversion"
)

// Machine validation test definitions and external configs:
// crates/api-db/src/machine_validation_suites.rs and
// machine_validation_config.rs.

var mvPgTypes = pgtype.NewMap()

// --- model ----------------------------------------------------------------------

// MachineValidationTest is model's MachineValidationTest: one revision row
// of machine_validation_tests.
type MachineValidationTest struct {
	TestID             string
	Name               string
	Description        *string
	Contexts           []string
	ImgName            *string
	ExecuteInHost      *bool
	ContainerArg       *string
	Command            string
	Args               string
	ExtraOutputFile    *string
	ExtraErrFile       *string
	ExternalConfigFile *string
	PreCondition       *string
	Timeout            *int64
	Version            configversion.ConfigVersion
	SupportedPlatforms []string
	ModifiedBy         string
	Verified           bool
	ReadOnly           bool
	CustomTags         *[]string
	Components         []string
	LastModifiedAt     time.Time
	IsEnabled          bool
	Plugin             *MachineValidationPlugin
	FullHostApproved   bool
}

// MachineValidationTestAddRequest is model's MachineValidationTestAddRequest.
type MachineValidationTestAddRequest struct {
	Name               string
	Description        *string
	Contexts           []string
	ImgName            *string
	ExecuteInHost      *bool
	ContainerArg       *string
	Command            string
	Args               string
	ExtraErrFile       *string
	ExternalConfigFile *string
	PreCondition       *string
	Timeout            *int64
	ExtraOutputFile    *string
	SupportedPlatforms []string
	ReadOnly           *bool
	CustomTags         []string
	Components         []string
	IsEnabled          *bool
	Plugin             *MachineValidationPlugin
}

// MachineValidationTestUpdatePayload is model's MachineValidationTestUpdatePayload.
type MachineValidationTestUpdatePayload struct {
	Name               *string
	Description        *string
	Contexts           []string
	ImgName            *string
	ExecuteInHost      *bool
	ContainerArg       *string
	Command            *string
	Args               *string
	ExtraErrFile       *string
	ExternalConfigFile *string
	PreCondition       *string
	Timeout            *int64
	ExtraOutputFile    *string
	SupportedPlatforms []string
	Verified           *bool
	CustomTags         []string
	Components         []string
	IsEnabled          *bool
	Plugin             *MachineValidationPlugin
}

// MachineValidationTestsGetRequest is model's MachineValidationTestsGetRequest.
type MachineValidationTestsGetRequest struct {
	SupportedPlatforms []string
	Contexts           []string
	TestID             *string
	ReadOnly           *bool
	CustomTags         []string
	Version            *string
	IsEnabled          *bool
	Verified           *bool
}

// MachineValidationExternalConfig is model's MachineValidationExternalConfig:
// one row of machine_validation_external_config.
type MachineValidationExternalConfig struct {
	Name        string
	Description string
	Config      []byte
	Version     configversion.ConfigVersion
}

// --- machine_validation_suites.rs -------------------------------------------------

// mvTestColumns is MachineValidationTest::db_table_columns().
const mvTestColumns = "test_id, name, description, contexts, img_name, execute_in_host, container_arg, command, args, extra_output_file, extra_err_file, external_config_file, pre_condition, timeout, version, supported_platforms, modified_by, verified, read_only, custom_tags, components, last_modified_at, is_enabled, plugin, full_host_approved"

// MachineValidationFindTests is machine_validation_suites::find (:38).
func MachineValidationFindTests(ctx context.Context, q Querier, req MachineValidationTestsGetRequest) ([]MachineValidationTest, error) {
	const op = "SELECT machine_validation_tests"
	b := newQueryBuilder("SELECT " + mvTestColumns + `
        FROM machine_validation_tests WHERE 1 = 1`)
	if len(req.SupportedPlatforms) > 0 {
		b.push(" AND supported_platforms && ").pushBind(req.SupportedPlatforms)
	}
	if len(req.Contexts) > 0 {
		b.push(" AND contexts && ").pushBind(req.Contexts)
	}
	if req.TestID != nil {
		b.push(" AND LOWER(test_id) = LOWER(").pushBind(*req.TestID).push(")")
	}
	if req.ReadOnly != nil {
		b.push(" AND read_only = ").pushBind(*req.ReadOnly)
	}
	if len(req.CustomTags) > 0 {
		b.push(" AND custom_tags && ").pushBind(req.CustomTags)
	}
	if req.Version != nil {
		b.push(" AND version = ").pushBind(*req.Version)
	}
	if req.IsEnabled != nil {
		b.push(" AND is_enabled = ").pushBind(*req.IsEnabled)
	}
	if req.Verified != nil {
		b.push(" AND verified = ").pushBind(*req.Verified)
	}
	b.push(" ORDER BY version DESC, name ASC")

	rows, err := q.QueryContext(ctx, b.sql.String(), b.args...)
	if err != nil {
		return nil, queryErr(op, err)
	}
	defer rows.Close()
	out := []MachineValidationTest{}
	for rows.Next() {
		var (
			t                                                           MachineValidationTest
			description                                                 string
			imgName, containerArg, outFile, errFile, cfgFile, condition sql.NullString
			inHost                                                      sql.NullBool
			timeout                                                     int64
			contexts, platforms, components                             pgtype.FlatArray[string]
			customTags                                                  pgtype.FlatArray[string]
			plugin                                                      []byte
		)
		if err := rows.Scan(&t.TestID, &t.Name, &description, mvPgTypes.SQLScanner(&contexts), &imgName, &inHost, &containerArg, &t.Command, &t.Args,
			&outFile, &errFile, &cfgFile, &condition, &timeout, &t.Version, mvPgTypes.SQLScanner(&platforms), &t.ModifiedBy, &t.Verified, &t.ReadOnly,
			mvPgTypes.SQLScanner(&customTags), mvPgTypes.SQLScanner(&components), &t.LastModifiedAt, &t.IsEnabled, &plugin, &t.FullHostApproved); err != nil {
			return nil, queryErr(op, err)
		}
		if contexts == nil || platforms == nil || components == nil {
			return nil, queryErr(op, errors.New("unexpected null; try decoding as an `Option`"))
		}
		if t.Plugin, err = mvDecodePlugin(plugin); err != nil {
			return nil, queryErr(op, err)
		}
		t.Description = &description
		t.Timeout = &timeout
		t.Contexts, t.SupportedPlatforms, t.Components = contexts, platforms, components
		if customTags != nil {
			tags := []string(customTags)
			t.CustomTags = &tags
		}
		t.ImgName, t.ContainerArg, t.ExtraOutputFile, t.ExtraErrFile = mvString(imgName), mvString(containerArg), mvString(outFile), mvString(errFile)
		t.ExternalConfigFile, t.PreCondition = mvString(cfgFile), mvString(condition)
		if inHost.Valid {
			t.ExecuteInHost = &inHost.Bool
		}
		t.LastModifiedAt = t.LastModifiedAt.UTC()
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(op, err)
	}
	return out, nil
}

// mvPlatformName applies save's and update's platform normalisation:
// `[ =;:@#\!?\-]` replaced by `_`, then ASCII lower case.
func mvPlatformNames(in []string) []string {
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.Map(func(r rune) rune {
			if strings.ContainsRune(" =;:@#!?-", r) {
				return '_'
			}
			return r
		}, p)
		out = append(out, mvASCIILower(p))
	}
	return out
}

// mvNoneIfEmpty is NoneIfEmpty for a Vec bound as an optional array.
func mvNoneIfEmpty(v []string) any {
	if len(v) == 0 {
		return nil
	}
	return v
}

const mvSaveTestSQL = `
        INSERT INTO machine_validation_tests (
            test_id,
            name,
            description,
            img_name,
            container_arg,
            execute_in_host,
            external_config_file,
            command,
            args,
            extra_output_file,
            extra_err_file,
            pre_condition,
            contexts,
            timeout,
            version,
            supported_platforms,
            modified_by,
            verified,
            read_only,
            custom_tags,
            components,
            is_enabled,
            plugin
        ) VALUES (
            $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23
        )
        RETURNING test_id
        `

// MachineValidationSaveTest is machine_validation_suites::save (:96).
func MachineValidationSaveTest(ctx context.Context, q Querier, req MachineValidationTestAddRequest, version configversion.ConfigVersion) (string, error) {
	testID := MachineValidationGenerateTestID(req.Name)
	platforms := mvPlatformNames(req.SupportedPlatforms)

	description := ""
	if req.Description != nil {
		description = *req.Description
	}
	executeInHost := req.ExecuteInHost != nil && *req.ExecuteInHost
	timeout := int64(7200)
	if req.Timeout != nil {
		timeout = *req.Timeout
	}
	readOnly := req.ReadOnly != nil && *req.ReadOnly
	// Plugin revisions must be explicitly verified before they can be enabled.
	isEnabled := false
	if req.Plugin == nil {
		isEnabled = req.IsEnabled == nil || *req.IsEnabled
	}
	plugin, err := mvPluginArg(req.Plugin)
	if err != nil {
		return "", err
	}
	components := req.Components
	if len(components) == 0 {
		components = []string{"Compute"}
	}
	var returned string
	if err := q.QueryRowContext(ctx, mvSaveTestSQL,
		testID, req.Name, description, mvNullable(req.ImgName), mvNullable(req.ContainerArg), executeInHost, mvNullable(req.ExternalConfigFile),
		req.Command, req.Args, mvNullable(req.ExtraOutputFile), mvNullable(req.ExtraErrFile), mvNullable(req.PreCondition), mvStrings(req.Contexts),
		timeout, version.VersionString(), platforms, "User", false, readOnly, mvNoneIfEmpty(req.CustomTags), components, isEnabled, plugin,
	).Scan(&returned); err != nil {
		return "", queryErr("INSERT machine_validation_tests", err)
	}
	return testID, nil
}

const mvUpdateTestSQL = `
        UPDATE machine_validation_tests SET
            name = COALESCE($1, name),
            description = COALESCE($2, description),
            img_name = COALESCE($3, img_name),
            container_arg = COALESCE($4, container_arg),
            execute_in_host = COALESCE($5, execute_in_host),
            external_config_file = COALESCE($6, external_config_file),
            command = COALESCE($7, command),
            args = COALESCE($8, args),
            extra_output_file = COALESCE($9, extra_output_file),
            extra_err_file = COALESCE($10, extra_err_file),
            pre_condition = COALESCE($11, pre_condition),
            contexts = COALESCE($12, contexts),
            timeout = COALESCE($13, timeout),
            supported_platforms = COALESCE($14, supported_platforms),
            custom_tags = COALESCE($15, custom_tags),
            components = COALESCE($16, components),
            is_enabled = COALESCE($17, is_enabled),
            verified = $18,
            modified_by = $19
        WHERE test_id = $20 AND version = $21
        RETURNING test_id
        `

// MachineValidationUpdateTest is machine_validation_suites::update (:198).
// payload nil is the request without a payload.
func MachineValidationUpdateTest(ctx context.Context, q Querier, testID, version string, payload *MachineValidationTestUpdatePayload) (string, error) {
	if payload == nil {
		return "", &MachineValidationInvalidArgumentError{Message: "Payload is missing"}
	}
	platforms := mvPlatformNames(payload.SupportedPlatforms)
	// Match prior behavior: any update without an explicit `verified` forces re-verification.
	verified := payload.Verified != nil && *payload.Verified

	var returned string
	switch err := q.QueryRowContext(ctx, mvUpdateTestSQL,
		mvNullable(payload.Name), mvNullable(payload.Description), mvNullable(payload.ImgName), mvNullable(payload.ContainerArg),
		mvNullable(payload.ExecuteInHost), mvNullable(payload.ExternalConfigFile), mvNullable(payload.Command), mvNullable(payload.Args),
		mvNullable(payload.ExtraOutputFile), mvNullable(payload.ExtraErrFile), mvNullable(payload.PreCondition), mvNoneIfEmpty(payload.Contexts),
		mvNullable(payload.Timeout), mvNoneIfEmpty(platforms), mvNoneIfEmpty(payload.CustomTags), mvNoneIfEmpty(payload.Components),
		mvNullable(payload.IsEnabled), verified, "User", testID, version,
	).Scan(&returned); {
	case errors.Is(err, sql.ErrNoRows):
		return "", &MachineValidationInvalidArgumentError{Message: fmt.Sprintf("No row updated for test_id=%s version=%s", testID, version)}
	case err != nil:
		return "", queryErr("UPDATE machine_validation_tests", err)
	}
	return returned, nil
}

// MachineValidationCloneTest is machine_validation_suites::clone (:297):
// save the test again under its next version.
func MachineValidationCloneTest(ctx context.Context, q Querier, test *MachineValidationTest) (string, configversion.ConfigVersion, error) {
	req := MachineValidationTestAddRequest{
		Name:               test.Name,
		Description:        test.Description,
		Contexts:           test.Contexts,
		ImgName:            test.ImgName,
		ExecuteInHost:      test.ExecuteInHost,
		ContainerArg:       test.ContainerArg,
		Command:            test.Command,
		Args:               test.Args,
		ExtraErrFile:       test.ExtraErrFile,
		ExternalConfigFile: test.ExternalConfigFile,
		PreCondition:       test.PreCondition,
		Timeout:            test.Timeout,
		ExtraOutputFile:    test.ExtraOutputFile,
		SupportedPlatforms: test.SupportedPlatforms,
		Components:         test.Components,
		IsEnabled:          &test.IsEnabled,
		Plugin:             test.Plugin,
	}
	if test.CustomTags != nil {
		req.CustomTags = *test.CustomTags
	}
	next := test.Version.Increment()
	testID, err := MachineValidationSaveTest(ctx, q, req, next)
	return testID, next, err
}

// MachineValidationMarkTestVerified is machine_validation_suites::mark_verified (:327).
func MachineValidationMarkTestVerified(ctx context.Context, q Querier, testID string, version configversion.ConfigVersion) (string, error) {
	verified := true
	return MachineValidationUpdateTest(ctx, q, testID, version.VersionString(), &MachineValidationTestUpdatePayload{Verified: &verified})
}

// MachineValidationEnableDisableTest is
// machine_validation_suites::enable_disable (:343).
func MachineValidationEnableDisableTest(ctx context.Context, q Querier, testID string, version configversion.ConfigVersion, isEnabled, isVerified, isPlugin bool) (string, error) {
	versionString := version.VersionString()
	isEnabled = isEnabled && (!isPlugin || isVerified)
	if isEnabled && isPlugin {
		// Run items are keyed by test ID. Keep one enabled revision for a
		// plugin family so later selection has one unambiguous definition.
		if _, err := q.ExecContext(ctx, "SELECT 1 FROM machine_validation_tests WHERE test_id = $1 FOR UPDATE", testID); err != nil {
			return "", queryErr("lock machine validation plugin revisions", err)
		}
		if _, err := q.ExecContext(ctx, "UPDATE machine_validation_tests SET is_enabled = FALSE "+
			"WHERE test_id = $1 AND version <> $2 AND plugin IS NOT NULL AND is_enabled = TRUE", testID, versionString); err != nil {
			return "", queryErr("disable previous machine validation plugin revisions", err)
		}
	}
	return MachineValidationUpdateTest(ctx, q, testID, versionString, &MachineValidationTestUpdatePayload{IsEnabled: &isEnabled, Verified: &isVerified})
}

// MachineValidationApproveFullHost is
// machine_validation_suites::approve_full_host (:387).
func MachineValidationApproveFullHost(ctx context.Context, q Querier, testID string, version configversion.ConfigVersion) (string, error) {
	versionString := version.VersionString()
	var returned string
	switch err := q.QueryRowContext(ctx, "UPDATE machine_validation_tests SET full_host_approved = TRUE "+
		"WHERE test_id = $1 AND version = $2 RETURNING test_id", testID, versionString).Scan(&returned); {
	case errors.Is(err, sql.ErrNoRows):
		return "", &MachineValidationInvalidArgumentError{Message: fmt.Sprintf("machine validation test revision not found: %s %s", testID, versionString)}
	case err != nil:
		return "", queryErr("approve machine validation full-host access", err)
	}
	return returned, nil
}

// --- machine_validation_config.rs ---------------------------------------------------

// mvExternalConfigColumns is MachineValidationExternalConfig::db_table_columns().
const mvExternalConfigColumns = "name, description, config, version"

func mvScanExternalConfig(row mvScanner) (*MachineValidationExternalConfig, error) {
	var c MachineValidationExternalConfig
	if err := row.Scan(&c.Name, &c.Description, &c.Config, &c.Version); err != nil {
		return nil, err
	}
	if c.Config == nil {
		c.Config = []byte{}
	}
	return &c, nil
}

// MachineValidationFindConfigByName is
// machine_validation_config::find_config_by_name (:27).
func MachineValidationFindConfigByName(ctx context.Context, q Querier, name string) (*MachineValidationExternalConfig, error) {
	query := "SELECT " + mvExternalConfigColumns + " FROM machine_validation_external_config WHERE name=$1"
	c, err := mvScanExternalConfig(q.QueryRowContext(ctx, query, name))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, &NotFoundError{Kind: "machine_validation_external_config", ID: name}
	case err != nil:
		return nil, queryErr(query, err)
	}
	return c, nil
}

// MachineValidationFindConfigs is machine_validation_config::find_configs
// (:103): the configs named in names, or all of them when names is empty.
func MachineValidationFindConfigs(ctx context.Context, q Querier, names []string) ([]MachineValidationExternalConfig, error) {
	query := "SELECT " + mvExternalConfigColumns + ` FROM machine_validation_external_config
         WHERE cardinality($1::text[]) = 0 OR name = ANY($1)`
	rows, err := q.QueryContext(ctx, query, mvStrings(names))
	if err != nil {
		return nil, queryErr(query, err)
	}
	defer rows.Close()
	out := []MachineValidationExternalConfig{}
	for rows.Next() {
		c, err := mvScanExternalConfig(rows)
		if err != nil {
			return nil, queryErr(query, err)
		}
		out = append(out, *c)
	}
	if err := rows.Err(); err != nil {
		return nil, queryErr(query, err)
	}
	return out, nil
}

// MachineValidationRemoveConfig is machine_validation_config::remove_config (:125).
func MachineValidationRemoveConfig(ctx context.Context, q Querier, name string) (*MachineValidationExternalConfig, error) {
	query := "DELETE FROM machine_validation_external_config WHERE name=$1 RETURNING " + mvExternalConfigColumns
	c, err := mvScanExternalConfig(q.QueryRowContext(ctx, query, name))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, &NotFoundError{Kind: "machine_validation_external_config", ID: name}
	case err != nil:
		return nil, queryErr(query, err)
	}
	return c, nil
}
