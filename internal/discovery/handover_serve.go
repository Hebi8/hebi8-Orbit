package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
)

type ServePlan struct {
	Origin string
	Port   int
	Create bool
}
type serveStatus struct {
	TCP map[string]json.RawMessage
	Web map[string]struct {
		Handlers map[string]struct{ Proxy string }
	}
	AllowFunnel map[string]bool
}

func currentServe(ctx context.Context) (serveStatus, error) {
	var status serveStatus
	raw, err := exec.CommandContext(ctx, FindTailscaleBin(), "serve", "status", "--json").Output()
	if err != nil {
		return status, err
	}
	err = json.Unmarshal(raw, &status)
	return status, err
}

// PlanHubServe prefers an existing private root proxy. Free ports must have
// neither Web nor TCP handlers, including non-HTTP forwarding and Funnel.
func PlanHubServe(ctx context.Context, addr string) (ServePlan, error) {
	host := strings.TrimPrefix(LocalServeOrigin(ctx), "https://")
	if host == "" {
		return ServePlan{}, fmt.Errorf("target needs a configured HTTPS hubOrigin or a connected Tailscale node")
	}
	status, err := currentServe(ctx)
	if err != nil {
		return ServePlan{}, err
	}
	return status.plan(host, addr)
}
func (s serveStatus) plan(host, addr string) (ServePlan, error) {
	var free ServePlan
	for _, port := range []int{443, 4443, 8443, 10000, 14443} {
		n := strconv.Itoa(port)
		address := net.JoinHostPort(host, n)
		origin := "https://" + address
		if port == 443 {
			origin = "https://" + host
		}
		route, used := s.Web[address]
		if s.AllowFunnel[address] {
			continue
		}
		if used && strings.TrimSuffix(route.Handlers["/"].Proxy, "/") == "http://"+addr {
			return ServePlan{Origin: origin, Port: port}, nil
		}
		if free.Port == 0 && !used && s.TCP[n] == nil {
			free = ServePlan{Origin: origin, Port: port, Create: true}
		}
	}
	if free.Port != 0 {
		return free, nil
	}
	return ServePlan{}, fmt.Errorf("no unused private Serve port")
}
func (p ServePlan) Enable(ctx context.Context, addr string) error {
	out, err := exec.CommandContext(ctx, FindTailscaleBin(), "serve", "--bg", "--https="+strconv.Itoa(p.Port), "http://"+addr).CombinedOutput()
	if err != nil {
		return fmt.Errorf("configure Serve: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
func (p ServePlan) Remove(ctx context.Context, addr string) error {
	status, err := currentServe(ctx)
	if err != nil {
		return err
	}
	key := strings.TrimPrefix(p.Origin, "https://")
	if p.Port == 443 {
		key += ":443"
	}
	route, ok := status.Web[key]
	if !ok || len(route.Handlers) != 1 || status.AllowFunnel[key] || route.Handlers["/"].Proxy != "http://"+addr {
		return nil
	}
	return exec.CommandContext(ctx, FindTailscaleBin(), "serve", "--https="+strconv.Itoa(p.Port), "off").Run()
}
