package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// nodeTokenFile is the on-disk node token, bound to the gateway URL and node
// id so a moved/renamed node or a different gateway does not reuse it.
// Previous is the token that was current before the latest rotation; it is
// kept so a rejected current token can fall back to it.
type nodeTokenFile struct {
	GatewayURL string `json:"gateway_url"`
	NodeID     string `json:"node_id"`
	Token      string `json:"token"`
	Previous   string `json:"previous,omitempty"`
}

// tokenTmp is the prefix of a token file being written.
const tokenTmp = ".node-token-"

// removeTokenLeftovers removes the half-written files that a crash left
// beside the token file.
func removeTokenLeftovers(path string) {
	dir := filepath.Dir(path)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tokenTmp) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func normalizeGatewayURL(u string) string { return strings.TrimRight(strings.TrimSpace(u), "/") }

// loadNodeTokenFile reads path and returns the file only when it is bound to
// the same gateway URL and node id. A missing or foreign file yields a zero
// struct and nil error.
func loadNodeTokenFile(path, gatewayURL, nodeID string) (nodeTokenFile, error) {
	if path == "" {
		return nodeTokenFile{}, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nodeTokenFile{}, nil
	}
	if err != nil {
		return nodeTokenFile{}, err
	}
	var f nodeTokenFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nodeTokenFile{}, fmt.Errorf("node-token file malformed: %w", err)
	}
	if normalizeGatewayURL(f.GatewayURL) != normalizeGatewayURL(gatewayURL) || f.NodeID != nodeID {
		return nodeTokenFile{}, nil
	}
	return f, nil
}

// loadNodeToken is loadNodeTokenFile returning the current token only.
func loadNodeToken(path, gatewayURL, nodeID string) (string, error) {
	f, err := loadNodeTokenFile(path, gatewayURL, nodeID)
	if err != nil {
		return "", err
	}
	return f.Token, nil
}

// saveNodeTokens atomically writes the token file with mode 0600.
func saveNodeTokens(path, gatewayURL, nodeID, current, previous string) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(nodeTokenFile{
		GatewayURL: normalizeGatewayURL(gatewayURL),
		NodeID:     nodeID,
		Token:      current,
		Previous:   previous,
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tokenTmp+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return nil
}

// saveNodeToken is saveNodeTokens with no previous token.
func saveNodeToken(path, gatewayURL, nodeID, token string) error {
	return saveNodeTokens(path, gatewayURL, nodeID, token, "")
}
