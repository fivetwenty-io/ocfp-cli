package pve

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
)

// pveGroupNameRegex matches the constraint PVE places on firewall group names:
// must start with a letter and be 2-18 chars of [A-Za-z0-9_-]. Names that
// don't satisfy this (e.g. OCFP bloc names starting with a digit, or names
// longer than 18 chars) are sanitized via sanitizePVEGroupName before being
// sent on the wire. The original name is preserved in the group's comment.
var pveGroupNameRegex = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{1,17}$`)

// pveOCFPCommentRegex extracts the original OCFP name embedded by
// CreateSecurityGroup in the PVE firewall group comment. CreateSecurityGroup
// writes one of these forms:
//
//	"ocfp:<name>"
//	"ocfp:<name> - <description>"
//	"<description> (ocfp:<name>)"   // legacy, still parsed for backward compat
//
// The capture group returns just <name>.
var pveOCFPCommentRegex = regexp.MustCompile(`ocfp:([A-Za-z0-9._-]+)`)

// pveRedundantDescPrefix matches the legacy "Security group for " / "Security
// group " prefix that bootstrap descriptions historically carried. Stripped
// from the comment because the PVE UI column is already labeled "Comment" on
// a firewall-groups page — the words add no information.
var pveRedundantDescPrefix = regexp.MustCompile(`(?i)^security group(?:\s+for)?\s+`)

//nolint:unused // referenced by managers_test.go boundary checks
const pveGroupNameMaxLen = 18

// extractOCFPNameFromComment returns the original OCFP-side name if the PVE
// group comment carries an "ocfp:<name>" marker (see CreateSecurityGroup).
// Returns empty string when no marker is present, in which case callers
// should fall back to the on-wire PVE group ID.
func extractOCFPNameFromComment(comment string) string {
	match := pveOCFPCommentRegex.FindStringSubmatch(comment)
	if len(match) >= 2 {
		return match[1]
	}

	return ""
}

// sanitizePVEGroupName returns name unchanged when it already satisfies the
// PVE firewall group regex; otherwise it returns a deterministic, regex-safe
// identifier derived from a 32-bit FNV-1a hash of the original. The mapping
// is stable for the lifetime of the input string so subsequent
// Get/Delete/Assign calls can reproduce it without state lookup.
func sanitizePVEGroupName(name string) string {
	if pveGroupNameRegex.MatchString(name) {
		return name
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(name))

	// "g-" prefix guarantees the first-char-must-be-letter constraint;
	// 8 hex chars keeps total length at 10 (well under the 18 limit).
	return fmt.Sprintf("g-%08x", h.Sum32())
}

// SecurityManager handles Proxmox firewall operations.
type SecurityManager struct {
	client *Client
}

// CreateSecurityGroup creates a firewall security group.
func (m *SecurityManager) CreateSecurityGroup(ctx context.Context, req *cpi.CreateSecurityGroupRequest) (*cpi.SecurityGroup, error) {
	pveName := sanitizePVEGroupName(req.Name)

	logger.WithOperation("CreateSecurityGroup").Infof("Creating firewall group: %s (pve_name=%s)", req.Name, pveName)

	// Preserve the original (human-readable) name in the group comment so
	// operators can map the PVE-side identifier back to the OCFP resource.
	// Format: "ocfp:<name> - <description>" — the marker leads so the PVE
	// firewall UI sorts/filters by it cleanly. Strip the redundant
	// "Security group [for]" prefix that bootstrap descriptions historically
	// included.
	desc := strings.TrimSpace(pveRedundantDescPrefix.ReplaceAllString(req.Description, ""))

	comment := "ocfp:" + req.Name
	if desc != "" {
		comment = comment + " - " + desc
	}

	// Create cluster-level firewall group
	params := map[string]interface{}{
		"group":   pveName,
		"comment": comment,
	}

	_, err := m.client.pveClient.PostCtx(ctx, "/cluster/firewall/groups", params)
	if err != nil {
		// Check if already exists
		if strings.Contains(err.Error(), "already exists") {
			logger.Infof("Firewall group %s already exists", pveName)
		} else {
			return nil, fmt.Errorf("failed to create firewall group: %w", err)
		}
	}

	// Add rules if provided — use the sanitized PVE name on the wire.
	for _, rule := range req.Rules {
		_ = m.AddSecurityRule(ctx, pveName, rule)
	}

	return &cpi.SecurityGroup{
		ID:          pveName,
		Name:        req.Name,
		Description: req.Description,
		Rules:       req.Rules,
		Tags:        req.Tags,
		CreatedAt:   time.Now(),
	}, nil
}

// GetSecurityGroup retrieves a firewall group.
func (m *SecurityManager) GetSecurityGroup(ctx context.Context, id string) (*cpi.SecurityGroup, error) { //nolint:varnamelen // id is clear in context
	pveID := sanitizePVEGroupName(id)
	path := "/cluster/firewall/groups/" + pveID

	resp, err := m.client.pveClient.GetCtx(ctx, path, nil)
	if err != nil {
		return nil, ErrSecurityGroupNotFound(id)
	}

	data, ok := resp.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%w: %T", ErrUnexpectedResponseType, resp)
	}

	// Parse rules
	var rules []*cpi.SecurityRule

	for i, item := range data { //nolint:varnamelen // i is clear in context
		ruleData, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		rules = append(rules, parsePVERule(ruleData, i))
	}

	return &cpi.SecurityGroup{
		ID:    pveID,
		Name:  id,
		Rules: rules,
		Tags:  make(map[string]string),
	}, nil
}

// parsePVERule converts one PVE firewall rule into a cpi.SecurityRule using
// the canonical spellings the rest of the CLI compares against. PVE reports
// the direction as "in" or "out", omits proto and source for "any", and may
// give a bare IP for a source. The source keeps 0.0.0.0/0, ::/0, and no source
// apart, because they are different rules.
func parsePVERule(ruleData map[string]interface{}, index int) *cpi.SecurityRule {
	rule := &cpi.SecurityRule{
		ID:           strconv.Itoa(index),
		Direction:    cpi.NormalizeDirection(getStringFromMap(ruleData, pveKeyType)),
		Protocol:     cpi.NormalizeProtocol(getStringFromMap(ruleData, "proto")),
		RemoteIPCIDR: cpi.NormalizeRemoteCIDRExact(getStringFromMap(ruleData, "source")),
		Description:  getStringFromMap(ruleData, "comment"),
	}

	// PVE numbers rules by "pos", which is what the delete endpoint takes.
	if pos, ok := ruleData["pos"]; ok {
		switch v := pos.(type) {
		case float64:
			rule.ID = strconv.Itoa(int(v))
		case int:
			rule.ID = strconv.Itoa(v)
		case string:
			rule.ID = v
		}
	}

	rule.Attributes = pveRuleAttributes(ruleData)

	dport := strings.TrimSpace(getStringFromMap(ruleData, "dport"))
	if dport == "" {
		return rule
	}

	if lo, hi, found := strings.Cut(dport, ":"); found {
		_, _ = fmt.Sscanf(lo, "%d", &rule.PortRangeMin)
		_, _ = fmt.Sscanf(hi, "%d", &rule.PortRangeMax)
	} else {
		_, _ = fmt.Sscanf(dport, "%d", &rule.PortRangeMin)
		rule.PortRangeMax = rule.PortRangeMin
	}

	return rule
}

// pveRuleModeled lists the PVE rule keys parsePVERule maps to typed
// SecurityRule fields, plus the bookkeeping keys that say nothing about what a
// rule does.
var pveRuleModeled = map[string]bool{ //nolint:gochecknoglobals // constant lookup table
	pveKeyType: true, "proto": true, "source": true, "comment": true,
	"dport": true, "pos": true, "digest": true,
}

// pveRuleAttributes returns every other field a PVE rule carries (action,
// enable, dest, sport, macro, iface, log, and so on) as strings, so that rule
// comparison does not treat two rules as the same when they differ in a field
// the typed SecurityRule cannot express. A destination port list or other
// spelling that the typed port range cannot hold is kept here verbatim.
func pveRuleAttributes(ruleData map[string]interface{}) map[string]string {
	attrs := make(map[string]string)

	for key, value := range ruleData {
		if pveRuleModeled[key] {
			continue
		}

		attrs[key] = strings.TrimSpace(fmt.Sprint(value))
	}

	dport := strings.TrimSpace(getStringFromMap(ruleData, "dport"))
	if strings.Trim(dport, "0123456789:") != "" || strings.Count(dport, ":") > 1 {
		attrs["dport"] = dport
	}

	return attrs
}

// ListSecurityGroups lists all firewall groups.
func (m *SecurityManager) ListSecurityGroups(ctx context.Context, filters map[string]string) ([]*cpi.SecurityGroup, error) {
	resp, err := m.client.pveClient.GetCtx(ctx, "/cluster/firewall/groups", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list firewall groups: %w", err)
	}

	data, ok := resp.([]interface{})
	if !ok {
		return []*cpi.SecurityGroup{}, nil
	}

	var groups []*cpi.SecurityGroup

	for _, item := range data {
		groupData, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		pveID := getStringFromMap(groupData, "group")
		comment := getStringFromMap(groupData, "comment")

		// Recover the original OCFP-side name when CreateSecurityGroup had to
		// hash it for PVE's 18-char regex; otherwise the on-wire ID is the
		// human name.
		displayName := extractOCFPNameFromComment(comment)
		if displayName == "" {
			displayName = pveID
		}

		// Apply name filter — match against the OCFP-side name so callers can
		// look up resources using the names they created with.
		if nameFilter, ok := filters["name"]; ok && displayName != nameFilter && pveID != nameFilter {
			continue
		}

		groups = append(groups, &cpi.SecurityGroup{
			ID:          pveID,
			Name:        displayName,
			Description: comment,
			Tags:        make(map[string]string),
		})
	}

	return groups, nil
}

// DeleteSecurityGroup deletes a firewall group. PVE refuses to delete a
// non-empty group ("Security group '<id>' is not empty"), so we flush every
// rule first by repeatedly deleting position 0 until the group is empty,
// then issue the group DELETE. Deleting position 0 each iteration is robust
// against PVE renumbering remaining rules after each delete.
func (m *SecurityManager) DeleteSecurityGroup(ctx context.Context, id string) error {
	pveID := sanitizePVEGroupName(id)
	groupPath := "/cluster/firewall/groups/" + pveID

	for {
		resp, err := m.client.pveClient.GetCtx(ctx, groupPath, nil)
		if err != nil {
			return m.absentGroup(ctx, pveID, err)
		}

		rules, ok := resp.([]interface{})
		if !ok || len(rules) == 0 {
			break
		}

		rulePath := groupPath + "/0"
		if _, err := m.client.pveClient.DeleteCtx(ctx, rulePath, nil); err != nil {
			return fmt.Errorf("failed to remove firewall rule before group delete: %w", err)
		}
	}

	if _, err := m.client.pveClient.DeleteCtx(ctx, groupPath, nil); err != nil {
		return typeNotFound(fmt.Errorf("failed to delete firewall group: %w", err))
	}

	return nil
}

// absentGroup decides what a failed read of a firewall group means. Proxmox
// answers a group that doesn't exist with a plain server error, so the list of
// groups has to say that it is gone. It returns nil when it is, and an error
// that carries readErr when the group is still there or nobody can tell.
func (m *SecurityManager) absentGroup(ctx context.Context, pveID string, readErr error) error {
	groups, err := m.ListSecurityGroups(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to read firewall group %s: %w", pveID, errors.Join(readErr, err))
	}

	for _, group := range groups {
		if group.ID == pveID {
			return fmt.Errorf("failed to read firewall group %s: %w", pveID, readErr)
		}
	}

	return nil
}

// buildPVERuleParams returns the request body AddSecurityRule posts for a
// rule. Every rule is written as an enabled ACCEPT rule; the direction becomes
// "in" or "out", and proto, dport, source, and comment are set only when the
// rule has them.
func buildPVERuleParams(rule *cpi.SecurityRule) map[string]interface{} {
	// Map direction
	ruleType := "in"
	if cpi.NormalizeDirection(rule.Direction) == cpi.DirectionEgress {
		ruleType = "out"
	}

	// Build port specification
	var dport string

	if rule.PortRangeMin > 0 {
		if rule.PortRangeMax > rule.PortRangeMin {
			dport = fmt.Sprintf("%d:%d", rule.PortRangeMin, rule.PortRangeMax)
		} else {
			dport = strconv.Itoa(rule.PortRangeMin)
		}
	}

	params := map[string]interface{}{
		pveKeyType:   ruleType,
		"action":     "ACCEPT",
		pveKeyEnable: 1,
	}

	if proto := cpi.NormalizeProtocol(rule.Protocol); proto != "all" {
		params["proto"] = proto
	}

	if dport != "" {
		params["dport"] = dport
	}

	if rule.RemoteIPCIDR != "" {
		params["source"] = rule.RemoteIPCIDR
	}

	if rule.Description != "" {
		params["comment"] = rule.Description
	}

	return params
}

// AddSecurityRule adds a rule to a firewall group.
func (m *SecurityManager) AddSecurityRule(ctx context.Context, groupID string, rule *cpi.SecurityRule) error {
	path := "/cluster/firewall/groups/" + sanitizePVEGroupName(groupID)
	params := buildPVERuleParams(rule)

	_, err := m.client.pveClient.PostCtx(ctx, path, params)
	if err != nil {
		// Ignore duplicate rule errors
		if strings.Contains(err.Error(), "already exists") {
			return nil
		}

		return fmt.Errorf("failed to add firewall rule: %w", err)
	}

	return nil
}

// RemoveSecurityRule removes a rule from a firewall group.
func (m *SecurityManager) RemoveSecurityRule(ctx context.Context, groupID string, ruleID string) error {
	path := fmt.Sprintf("/cluster/firewall/groups/%s/%s", sanitizePVEGroupName(groupID), ruleID)

	_, err := m.client.pveClient.DeleteCtx(ctx, path, nil)
	if err != nil {
		return fmt.Errorf("failed to remove firewall rule: %w", err)
	}

	return nil
}

// ListSecurityRules lists rules in a firewall group.
func (m *SecurityManager) ListSecurityRules(ctx context.Context, groupID string) ([]*cpi.SecurityRule, error) {
	sg, err := m.GetSecurityGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}

	return sg.Rules, nil
}

// LoadBalancerManager handles load balancer operations (not natively supported).
type LoadBalancerManager struct {
	client *Client
}

// CreateLoadBalancer creates a load balancer (not supported).
func (m *LoadBalancerManager) CreateLoadBalancer(_ctx context.Context, _req *cpi.CreateLoadBalancerRequest) (*cpi.LoadBalancer, error) {
	return nil, ErrLoadBalancersNotSupported
}

// GetLoadBalancer retrieves a load balancer.
func (m *LoadBalancerManager) GetLoadBalancer(_ctx context.Context, _id string) (*cpi.LoadBalancer, error) {
	return nil, ErrLoadBalancersNotSupported
}

// ListLoadBalancers lists load balancers.
func (m *LoadBalancerManager) ListLoadBalancers(_ctx context.Context, _filters map[string]string) ([]*cpi.LoadBalancer, error) {
	return []*cpi.LoadBalancer{}, nil
}

// UpdateLoadBalancer updates a load balancer.
func (m *LoadBalancerManager) UpdateLoadBalancer(_ctx context.Context, _id string, _req *cpi.UpdateLoadBalancerRequest) error {
	return ErrLoadBalancersNotSupported
}

// DeleteLoadBalancer deletes a load balancer.
func (m *LoadBalancerManager) DeleteLoadBalancer(_ctx context.Context, _id string) error {
	return ErrLoadBalancersNotSupported
}

// AddBackend adds a backend to a load balancer.
func (m *LoadBalancerManager) AddBackend(_ctx context.Context, _lbID string, _backend *cpi.Backend) error {
	return ErrLoadBalancersNotSupported
}

// RemoveBackend removes a backend from a load balancer.
func (m *LoadBalancerManager) RemoveBackend(_ctx context.Context, _lbID string, _backendID string) error {
	return ErrLoadBalancersNotSupported
}

// EnableBackend enables a backend.
func (m *LoadBalancerManager) EnableBackend(_ctx context.Context, _lbID string, _backendID string) error {
	return ErrEnableBackendNotImplemented
}

// DisableBackend disables a backend.
func (m *LoadBalancerManager) DisableBackend(_ctx context.Context, _lbID string, _backendID string) error {
	return ErrDisableBackendNotImplemented
}

// ConfigureHealthCheck configures a health check.
func (m *LoadBalancerManager) ConfigureHealthCheck(_ctx context.Context, _lbID string, _check *cpi.HealthCheck) error {
	return ErrLoadBalancersNotSupported
}

// GetHealthStatus retrieves health status.
func (m *LoadBalancerManager) GetHealthStatus(_ctx context.Context, _lbID string) (*cpi.HealthStatus, error) {
	return nil, ErrGetHealthStatusNotImplemented
}
