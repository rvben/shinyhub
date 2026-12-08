package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// MCP discovery outcomes. Only definite answers are stored.
const (
	MCPDiscoveryDiscovered = "discovered"
	MCPDiscoveryAbsent     = "absent"
)

// MCPDiscoveredTool is one read-only tool a deployment's MCP route listed.
type MCPDiscoveredTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// MCPDiscovery is the stored answer of one deployment's MCP route.
type MCPDiscovery struct {
	DeploymentID int64
	Status       string
	Tools        []MCPDiscoveredTool
}

// RecordMCPDiscovery stores a deployment's answer. The first answer stands:
// a deployment's code does not change, so a later probe has nothing to add.
func (s *Store) RecordMCPDiscovery(deploymentID int64, status string, tools []MCPDiscoveredTool) error {
	if status != MCPDiscoveryDiscovered && status != MCPDiscoveryAbsent {
		return fmt.Errorf("record MCP discovery: unknown status %q", status)
	}
	if status == MCPDiscoveryAbsent && len(tools) > 0 {
		return errors.New("record MCP discovery: an absent route has no tools")
	}
	if tools == nil {
		tools = []MCPDiscoveredTool{}
	}
	payload, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO deployment_mcp_discovery (deployment_id, status, tools_json)
		VALUES (?, ?, ?) ON CONFLICT (deployment_id) DO NOTHING`, deploymentID, status, string(payload))
	return err
}

// GetMCPDiscovery returns the stored answer, or ErrNotFound when the
// deployment has not given a definite one.
func (s *Store) GetMCPDiscovery(deploymentID int64) (*MCPDiscovery, error) {
	out := &MCPDiscovery{DeploymentID: deploymentID}
	var payload string
	err := s.db.QueryRow(`SELECT status, tools_json FROM deployment_mcp_discovery WHERE deployment_id = ?`, deploymentID).Scan(&out.Status, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(payload), &out.Tools); err != nil {
		return nil, fmt.Errorf("deployment %d MCP discovery: %w", deploymentID, err)
	}
	return out, nil
}
