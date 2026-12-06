package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/emptypb"

	pb "github.com/NVIDIA/infra-controller/rest-api/proto/core/gen/v1"
)

// rackGroupMember and rackGroupRack are the serde layout of
// expected_rack_groups.racks.
type rackGroupMember struct {
	Position     *uint32 `json:"position"`
	Type         string  `json:"type"`
	Manufacturer string  `json:"manufacturer"`
	ID           string  `json:"id"`
}

type rackGroupRack struct {
	RackID  string            `json:"rack_id"`
	Members []rackGroupMember `json:"members"`
}

type rackGroup struct {
	ID       string
	Topology string
	Protocol *string
	Racks    []rackGroupRack
	Name     string
	Desc     string
	Labels   string
}

const rackGroupColumns = `rack_group_id, topology, protocol, racks, metadata_name, metadata_description, metadata_labels`

func scanRackGroup(sc interface{ Scan(...any) error }) (*rackGroup, error) {
	var g rackGroup
	var protocol sql.NullString
	var racks string
	if err := sc.Scan(&g.ID, &g.Topology, &protocol, &racks, &g.Name, &g.Desc, &g.Labels); err != nil {
		return nil, err
	}
	g.Protocol = strPtr(protocol)
	dec := json.NewDecoder(strings.NewReader(racks))
	if err := dec.Decode(&g.Racks); err != nil {
		return nil, err
	}
	return &g, nil
}

func (g *rackGroup) toProto() (*pb.ExpectedRackGroup, error) {
	md, err := metadataToProto(g.Name, g.Desc, g.Labels)
	if err != nil {
		return nil, err
	}
	out := &pb.ExpectedRackGroup{RackGroupId: &pb.RackGroupId{Id: g.ID}, Topology: g.Topology, Metadata: md}
	if g.Protocol != nil {
		out.Protocol = *g.Protocol
	}
	for _, r := range g.Racks {
		pr := &pb.ExpectedRackGroupRack{RackId: &pb.RackId{Id: r.RackID}}
		for _, m := range r.Members {
			pr.Members = append(pr.Members, &pb.ExpectedRackGroupMember{
				Position: m.Position, Type: m.Type, Manufacturer: m.Manufacturer, Id: m.ID,
			})
		}
		out.Racks = append(out.Racks, pr)
	}
	return out, nil
}

func blankOrLong(s string) bool {
	return strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > 128
}

const rackGroupIDInvalid = "argument is invalid: rack_group_id must contain 1 to 128 characters and not be blank"

// AddExpectedRackGroup ports crates/api-core/src/handlers/expected_rack_group.rs:18
// with the conversion at crates/rpc/src/model/expected_rack_group.rs:74.
func (s *Server) AddExpectedRackGroup(ctx context.Context, req *pb.ExpectedRackGroup) (*emptypb.Empty, error) {
	if req.RackGroupId == nil {
		return nil, invalidArg("argument rack_group_id is missing")
	}
	id := req.RackGroupId.GetId()
	if blankOrLong(id) {
		return nil, invalidArg(rackGroupIDInvalid)
	}
	if blankOrLong(req.GetTopology()) {
		return nil, invalidArg("argument is invalid: topology must contain 1 to 128 characters and not be blank")
	}
	var protocol *string
	if p := req.GetProtocol(); p != "" {
		if blankOrLong(p) {
			return nil, invalidArg("argument is invalid: protocol must contain 1 to 128 characters and not be blank")
		}
		protocol = &p
	}
	racks := []rackGroupRack{}
	rackIDs := map[string]bool{}
	devices := map[[3]string]bool{}
	for _, r := range req.GetRacks() {
		if r.RackId == nil {
			return nil, invalidArg("argument racks.rack_id is missing")
		}
		rid := r.RackId.GetId()
		if strings.TrimSpace(rid) == "" || rackIDs[rid] {
			return nil, invalidArg("argument is invalid: racks must contain non-blank, unique rack identifiers")
		}
		rackIDs[rid] = true
		rack := rackGroupRack{RackID: rid, Members: []rackGroupMember{}}
		for _, m := range r.GetMembers() {
			if m.Position == nil {
				return nil, invalidArg("argument is invalid: member position is required")
			}
			if strings.TrimSpace(m.GetManufacturer()) == "" || strings.TrimSpace(m.GetId()) == "" {
				return nil, invalidArg("argument is invalid: member manufacturer and id must not be blank")
			}
			if t := m.GetType(); t != "Compute" && t != "Switch" && t != "PowerShelf" {
				return nil, invalidArg("argument is invalid: member type must be Compute, Switch or PowerShelf")
			}
			key := [3]string{m.GetType(), m.GetManufacturer(), m.GetId()}
			if devices[key] {
				return nil, invalidArg("argument is invalid: duplicate device member across racks")
			}
			devices[key] = true
			rack.Members = append(rack.Members, rackGroupMember{m.Position, m.GetType(), m.GetManufacturer(), m.GetId()})
		}
		racks = append(racks, rack)
	}
	md, err := metadataFromProto(req.GetMetadata())
	if err != nil {
		return nil, err
	}
	if err := md.validate(); err != nil {
		return nil, invalidArg("argument is invalid: invalid value: %s", err)
	}
	racksJSON, _ := json.Marshal(racks)
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO expected_rack_groups
        (rack_group_id, topology, protocol, racks, metadata_name, metadata_description, metadata_labels)
        VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, req.GetTopology(), nullable(protocol), string(racksJSON), md.Name, md.Description, md.labelsJSON())
		if err != nil {
			if c, _ := uniqueViolation(err); c == "expected_rack_groups_pkey" {
				return alreadyExists("expected_rack_group", id)
			}
			return dbErr(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// GetExpectedRackGroup ports handlers/expected_rack_group.rs:63.
func (s *Server) GetExpectedRackGroup(ctx context.Context, req *pb.ExpectedRackGroupRequest) (*pb.ExpectedRackGroup, error) {
	id := req.GetRackGroupId()
	if blankOrLong(id) {
		return nil, invalidArg(rackGroupIDInvalid)
	}
	g, err := scanRackGroup(s.db.QueryRowContext(ctx, `SELECT `+rackGroupColumns+` FROM expected_rack_groups WHERE rack_group_id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, notFound("expected_rack_group", id)
	}
	if err != nil {
		return nil, dbErr(err)
	}
	out, err := g.toProto()
	if err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// GetAllExpectedRackGroups ports handlers/expected_rack_group.rs:79.
func (s *Server) GetAllExpectedRackGroups(ctx context.Context, _ *emptypb.Empty) (*pb.ExpectedRackGroupList, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+rackGroupColumns+` FROM expected_rack_groups ORDER BY rack_group_id`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.ExpectedRackGroupList{}
	for rows.Next() {
		g, err := scanRackGroup(rows)
		if err != nil {
			return nil, dbErr(err)
		}
		p, err := g.toProto()
		if err != nil {
			return nil, dbErr(err)
		}
		out.ExpectedRackGroups = append(out.ExpectedRackGroups, p)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// deriveRackProfileID is crates/api-model/src/expected_rack.rs:31. Errors are
// bare InvalidArgument messages.
func deriveRackProfileID(g *rackGroup, rackID string) (string, error) {
	var rack *rackGroupRack
	for k := range g.Racks {
		if g.Racks[k].RackID == rackID {
			rack = &g.Racks[k]
			break
		}
	}
	if rack == nil {
		return "", invalidArg("rack %s is not declared in group %s", rackID, g.ID)
	}
	count := map[string]int{}
	for _, typ := range []string{"Compute", "Switch", "PowerShelf"} {
		for _, m := range rack.Members {
			if m.Type != typ {
				continue
			}
			if strings.TrimSpace(m.Manufacturer) == "" {
				return "", invalidArg("rack %s has a blank %s manufacturer", rackID, typ)
			}
			count[typ]++
		}
		if count[typ] == 0 && typ != "PowerShelf" {
			return "", invalidArg("rack %s has no %s members", rackID, typ)
		}
	}
	suffix := ""
	if count["PowerShelf"] == 0 {
		suffix = "_NO_POWERSHELF"
	}
	vendor := "NVIDIA"
vendors:
	for _, v := range []string{"WIWYNN", "LENOVO", "SMC"} {
		for _, m := range rack.Members {
			if asciiEqualFold(m.Manufacturer, v) || v == "SMC" && asciiEqualFold(m.Manufacturer, "Supermicro") {
				vendor = v
				break vendors
			}
		}
	}
	topology := g.Topology
	if g.Protocol != nil && *g.Protocol == "NVLINK_V6" {
		if head, tail, ok := strings.Cut(topology, "_"); ok && len(head) > 2 &&
			(strings.HasPrefix(head, "gb") || strings.HasPrefix(head, "GB")) && allDigits(head[2:]) {
			topology = "vr_" + tail
		}
	}
	return strings.ToUpper(topology) + "_" + vendor + suffix, nil
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	lower := func(c byte) byte {
		if c >= 'A' && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}
	for i := 0; i < len(a); i++ {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

const expectedRackColumns = `rack_id, rack_profile_id, metadata_name, metadata_description, metadata_labels,
        rack_group_id`

func scanExpectedRack(sc interface{ Scan(...any) error }) (*pb.ExpectedRack, error) {
	var id, profile, name, desc, labels string
	var group sql.NullString
	if err := sc.Scan(&id, &profile, &name, &desc, &labels, &group); err != nil {
		return nil, err
	}
	md, err := metadataToProto(name, desc, labels)
	if err != nil {
		return nil, err
	}
	out := &pb.ExpectedRack{RackId: &pb.RackId{Id: id}, RackProfileId: &pb.RackProfileId{Id: profile}, Metadata: md}
	if group.Valid {
		out.RackGroupId = &pb.RackGroupId{Id: group.String}
	}
	return out, nil
}

// AddExpectedRack ports crates/api-core/src/handlers/expected_rack.rs:71.
func (s *Server) AddExpectedRack(ctx context.Context, req *pb.ExpectedRack) (*emptypb.Empty, error) {
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if req.RackId == nil {
			return invalidArg("rack_id is required")
		}
		rackID := req.RackId.GetId()
		_, err := scanExpectedRack(tx.QueryRowContext(ctx, `SELECT `+expectedRackColumns+`
        FROM expected_racks WHERE rack_id=$1`, rackID))
		if err == nil {
			return alreadyExists("expected_rack", rackID)
		}
		if err != sql.ErrNoRows {
			return dbErr(err)
		}
		// derive_expected_rack (:28).
		contains, _ := json.Marshal([]map[string]string{{"rack_id": rackID}})
		rows, err := tx.QueryContext(ctx, `SELECT `+rackGroupColumns+` FROM expected_rack_groups WHERE racks @> $1 ORDER BY rack_group_id LIMIT 2 FOR SHARE`, string(contains))
		if err != nil {
			return dbErr(err)
		}
		var groups []*rackGroup
		for rows.Next() {
			g, err := scanRackGroup(rows)
			if err != nil {
				rows.Close()
				return dbErr(err)
			}
			groups = append(groups, g)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return dbErr(err)
		}
		switch len(groups) {
		case 0:
			return invalidArg("no expected rack group contains rack %s", rackID)
		case 2:
			return invalidArg("multiple expected rack groups contain rack %s", rackID)
		}
		profile, err := deriveRackProfileID(groups[0], rackID)
		if err != nil {
			return err
		}
		if _, ok := s.cfg.RackProfiles[profile]; !ok {
			return invalidArg("derived rack profile is not configured: %s", profile)
		}
		md, err := metadataFromProto(req.GetMetadata())
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO expected_racks
             (rack_id, rack_profile_id, metadata_name, metadata_description, metadata_labels, rack_group_id)
             VALUES
             ($1::varchar, $2::varchar, $3::varchar, $4::varchar, $5::jsonb, $6::varchar)
             RETURNING `+expectedRackColumns,
			rackID, profile, md.Name, md.Description, md.labelsJSON(), groups[0].ID)
		if err != nil {
			if c, _ := uniqueViolation(err); c == "expected_racks_pkey" {
				return alreadyExists("expected_rack", "rack_id already exists")
			}
			return dbErr(err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// GetExpectedRack ports handlers/expected_rack.rs:151.
func (s *Server) GetExpectedRack(ctx context.Context, req *pb.ExpectedRackRequest) (*pb.ExpectedRack, error) {
	id := req.GetRackId()
	if id == "" {
		return nil, invalidArg("invalid rack ID: RackId cannot be empty")
	}
	out, err := scanExpectedRack(s.db.QueryRowContext(ctx, `SELECT `+expectedRackColumns+`
        FROM expected_racks WHERE rack_id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, notFound("expected_rack", id)
	}
	if err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}

// GetAllExpectedRacks ports handlers/expected_rack.rs:169.
func (s *Server) GetAllExpectedRacks(ctx context.Context, _ *emptypb.Empty) (*pb.ExpectedRackList, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+expectedRackColumns+`
        FROM expected_racks`)
	if err != nil {
		return nil, dbErr(err)
	}
	defer rows.Close()
	out := &pb.ExpectedRackList{}
	for rows.Next() {
		r, err := scanExpectedRack(rows)
		if err != nil {
			return nil, dbErr(err)
		}
		out.ExpectedRacks = append(out.ExpectedRacks, r)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr(err)
	}
	return out, nil
}
