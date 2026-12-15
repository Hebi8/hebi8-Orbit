package handover

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
	"gopkg.in/yaml.v3"
)

const Pointer = "primary-generation"
const Retired = "primary-retired"

func writeYAML(path string, v any) error {
	raw, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	return Record(path, string(raw))
}

// Configure rebases Hub-owned storage only. Machine workspace paths stay device-local.
func Configure(ctx context.Context, dir, id, origin string, local protocol.HubConfig) error {
	config := filepath.Join(dir, "config")
	data := filepath.Join(dir, "data")
	path := filepath.Join(config, "hub.yaml")
	cfg, err := protocol.LoadHubConfig(path)
	if err != nil {
		return err
	}
	old := filepath.ToSlash(cfg.DataDir) + "/"
	cfg.ConfigDir = config
	cfg.DataDir = data
	cfg.ListenAddr = local.ListenAddr
	cfg.HubOrigin = origin
	cfg.RyugiServerHome = local.RyugiServerHome
	cfg.RyugiBin = local.RyugiBin
	cfg.RyugiHost = local.RyugiHost
	cfg.RyugiURLHost = local.RyugiURLHost
	cfg.RyugiPublicOrigin = local.RyugiPublicOrigin
	cfg.DevOpen = local.DevOpen
	cfg.DevToken = local.DevToken
	cfg.BusBin = local.BusBin
	cfg.BusSocketPath = local.BusSocketPath
	cfg.BusHTTPURL = local.BusHTTPURL
	cfg.BusHTTPToken = local.BusHTTPToken
	cfg.DisableAutoBus = local.DisableAutoBus
	if err = writeYAML(path, cfg); err != nil {
		return err
	}
	machinesPath := filepath.Join(config, "machines.yaml")
	machines, err := protocol.LoadMachinesConfig(machinesPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for mid, m := range machines.Machines {
		if mid == id {
			m.Transport = protocol.TransportLocalWS
		} else if m.Transport == protocol.TransportLocalWS {
			m.Transport = protocol.TransportRemoteWS
		}
		machines.Machines[mid] = m
	}
	if err = writeYAML(machinesPath, machines); err != nil {
		return err
	}
	st, err := store.Open(ctx, filepath.Join(data, "orbit.sqlite"))
	if err != nil {
		return err
	}
	defer st.Close()
	err = st.WithWriteTx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"machines", "registry_machines"} {
			if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET transport_mode=CASE WHEN machine_id=? THEN 'local_ws' ELSE 'remote_ws' END WHERE machine_id=? OR transport_mode='local_ws'", id, id); err != nil {
				return err
			}
		}
		for _, field := range [][2]string{{"projects", "mirror_bare_path"}, {"deliveries", "frozen_snapshot_dir"}, {"ryugi_bindings", "frozen_project_dir"}, {"delivery_blobs", "storage_path"}} {
			t, c := field[0], field[1]
			if _, err := tx.ExecContext(ctx, "UPDATE "+t+" SET "+c+"=? || substr("+c+",length(?)+1) WHERE substr("+c+",1,length(?))=?", filepath.ToSlash(data)+"/", old, old, old); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	ns, err := st.GetDynamicNetworkSettings(ctx)
	if err != nil {
		return err
	}
	order := []string{id}
	for _, m := range ns.DutyPriority {
		if m != id {
			order = append(order, m)
		}
	}
	ns.DutyPriority = order
	// The old host alias belongs to the retiring machine, not the workspace.
	ns.HubDisplayAlias = ""
	ns.TailscaleShared = strings.HasPrefix(origin, "https://")
	ns.TailscaleOrigin = origin
	_, err = st.SaveDynamicNetworkSettings(ctx, ns, "handover")
	return err
}

// Probe pins the expected generation so a pre-existing server cannot pass readiness.
func Probe(ctx context.Context, origin, id string, requireActive ...bool) error {
	req, err := http.NewRequestWithContext(ctx, "GET", origin+"/api/health", nil)
	if err != nil {
		return err
	}
	c := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var body struct {
		Active     bool
		OK         bool
		HandoverID string
	}
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&body) != nil || !body.OK || (len(requireActive) > 0 && requireActive[0] && !body.Active) || body.HandoverID != id {
		return fmt.Errorf("target health did not confirm generation")
	}
	return nil
}
