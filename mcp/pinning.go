package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
)

// ToolPin records the hash of a tool's definition (name + description + schema)
// so that a tampered tool description can be detected at startup.
type ToolPin struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
}

// ComputeToolPins returns the pins for all built-in tools.
func ComputeToolPins(s *Server) []ToolPin {
	tools := s.toolList()
	pins := make([]ToolPin, 0, len(tools))
	for _, t := range tools {
		h := sha256.Sum256([]byte(t.Name + "\x00" + t.Description + "\x00" + fmt.Sprintf("%v", t.InputSchema)))
		pins = append(pins, ToolPin{Name: t.Name, Hash: hex.EncodeToString(h[:])})
	}
	return pins
}

// VerifyToolPins checks that the current tool definitions match the pinned hashes.
// Returns an error listing any mismatches.
func VerifyToolPins(s *Server, pins []ToolPin) error {
	current := ComputeToolPins(s)
	pinMap := make(map[string]string)
	for _, p := range pins {
		pinMap[p.Name] = p.Hash
	}
	var mismatches []string
	for _, c := range current {
		if pinned, ok := pinMap[c.Name]; ok {
			if pinned != c.Hash {
				mismatches = append(mismatches, c.Name)
			}
		}
	}
	if len(mismatches) > 0 {
		return fmt.Errorf("tool description mismatch (possible tampering): %v", mismatches)
	}
	return nil
}

// SaveToolPins writes pins to a file for provenance.
func SaveToolPins(path string, pins []ToolPin) error {
	data, err := json.MarshalIndent(pins, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

// LoadToolPins reads pins from a file.
func LoadToolPins(path string) ([]ToolPin, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var pins []ToolPin
	if err := json.Unmarshal(data, &pins); err != nil {
		return nil, err
	}
	return pins, nil
}
