// SPDX-License-Identifier:Apache-2.0

package frr

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"os"
	"sync"
	"time"

	"github.com/go-kit/log/level"
	"github.com/metallb/frr-k8s/internal/logging"
	"github.com/metallb/frr-k8s/internal/reloader"
)

type ConfigHandler interface {
	ApplyConfig(config *Config) error
}

type StatusFetcher interface {
	GetStatus() Status
}

type StatusChanged func()

type Status struct {
	updateTime       string
	Current          string
	LastReloadResult string
	// ProbeTime is when this status was last verified by the poll loop
	// (the freshness half of the bounded proof; see reloader.Status).
	ProbeTime time.Time
	// AppliedRevisions is the content of the reloader's
	// applied-revisions file: the exact source identities (namespace,
	// name, UID, generation) whose configuration frr-reload.py fully
	// applied, extracted from the immutable input snapshot the reload
	// consumed (written only on reload success). nil until the first
	// revision-stamped successful reload (the boot state).
	AppliedRevisions map[string]reloader.SourceRef
	// Valid is the current-proof signal: true only while the input stamp
	// of the last successfully applied snapshot equals the stamp of the
	// currently published input. Any new publish - even one that leaves
	// every source identity unchanged - withdraws current proof until
	// that exact input is applied, so pending, failed, interrupted and
	// restarted applies never advertise current proof.
	Valid bool
}

type FRR struct {
	reloadConfig     chan reloadEvent
	Status           Status
	onStatusChanged  StatusChanged
	fallbackRouterID string
	lastHeartbeat    time.Time
	sync.Mutex
}

const ReloadSuccess = "success"

// Create a variable for os.Hostname() in order to make it easy to mock out
// in unit tests.
var osHostname = os.Hostname

func (f *FRR) ApplyConfig(config *Config) error {
	hostname, err := osHostname()
	if err != nil {
		return err
	}

	// TODO add internal wrapper
	config.Hostname = hostname
	if f.fallbackRouterID != "" {
		for _, r := range config.Routers {
			if r.RouterID == "" {
				r.RouterID = f.fallbackRouterID
			}
		}
	}
	f.reloadConfig <- reloadEvent{config: config}
	return nil
}

var netInterfaceAddrs = net.InterfaceAddrs

func hasIPv4Address() bool {
	addrs, err := netInterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil &&
			!ipnet.IP.IsLoopback() && !ipnet.IP.IsLinkLocalUnicast() {
			return true
		}
	}
	return false
}

func hashRouterID() (string, error) {
	hostname, err := osHostname()
	if err != nil {
		return "", err
	}
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, crc32.ChecksumIEEE([]byte(hostname)))
	return net.IP(b).String(), nil
}

var failureTimeout = time.Second * 5

func NewFRR(ctx context.Context, onStatusChanged StatusChanged, debounceTimeout time.Duration) (*FRR, error) {
	l := logging.GetLogger()
	res := &FRR{
		reloadConfig:    make(chan reloadEvent),
		onStatusChanged: onStatusChanged,
	}

	// On IPv6-only nodes, FRR defaults router-id to 0.0.0.0 (RFC 6286 violation).
	if !hasIPv4Address() {
		routerID, err := hashRouterID()
		if err != nil {
			return nil, fmt.Errorf("failed to generate fallback router-id: %w", err)
		}
		res.fallbackRouterID = routerID
		level.Info(l).Log("op", "startup", "msg", "no IPv4 address found, using fallback router-id", "routerID", res.fallbackRouterID)
	}

	debouncer(ctx, generateAndReloadConfigFile, res.reloadConfig, debounceTimeout, failureTimeout)
	res.pollStatus(ctx)
	return res, nil
}

func (f *FRR) GetStatus() Status {
	f.Lock()
	defer f.Unlock()
	return f.Status
}

func (f *FRR) pollStatus(ctx context.Context) {
	l := logging.GetLogger()
	var tickerIntervals = 30 * time.Second
	ticker := time.NewTicker(tickerIntervals)
	go func() {
		for {
			select {
			case <-ticker.C:
				status, err := fetchStatus()
				if err != nil {
					// This doesn't mean the reload failed, but
					// that we were not able to fetch the status.
					// The current-proof state is unknowable: withdraw
					// current proof while keeping the last-known
					// diagnostic status and identities as history, so
					// a monitoring gap can never look like proof.
					// ProbeTime is deliberately not refreshed: the
					// published evidence keeps aging so a reader sees
					// the writer going quiet as unknown, not valid.
					level.Error(l).Log("op", "fetch status", "error", err)
					nextValid, changed := reloader.ExportOnFetchError(f.Status.Valid)
					f.Lock()
					f.Status.Valid = nextValid
					f.Unlock()
					if changed && f.onStatusChanged != nil {
						f.onStatusChanged()
					}
					break
				}
				// This poll verified the published state: stamp the
				// freshness half of the bounded proof.
				status.ProbeTime = time.Now()
				// Export whenever anything visible changed, or whenever
				// the freshness heartbeat is due. Skipping only when
				// BOTH the reload timestamp and the current-proof
				// validity are unchanged AND no heartbeat is due closes
				// two gaps at once: a new published input arriving
				// before .status changes must withdraw proof (that poll
				// computes Valid=false and must not be skipped), and a
				// quiet pipeline must keep refreshing ProbeTime so a
				// silent writer is detectable. In steady state this
				// bounds status publication to one heartbeat per
				// interval per node.
				f.Lock()
				heartbeatDue := reloader.HeartbeatDue(f.lastHeartbeat, status.ProbeTime)
				f.Unlock()
				if !heartbeatDue &&
					!reloader.ShouldExport(f.Status.updateTime, status.updateTime, f.Status.Valid, status.Valid) {
					break
				}
				if status.updateTime != f.Status.updateTime && status.LastReloadResult != ReloadSuccess {
					level.Error(l).Log("op", "fetch status", "lastReloadResult", "failed")
					f.reloadConfig <- reloadEvent{useOld: true}
				}
				f.Lock()
				f.Status = status
				f.lastHeartbeat = status.ProbeTime
				f.Unlock()
				if f.onStatusChanged != nil {
					f.onStatusChanged()
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

const (
	statusFileName    = "/etc/frr_reloader/.status"
	runningConfig     = "/etc/frr_reloader/running-config"
	lastAppliedResult = "/etc/frr_reloader/last-error"
	appliedRevisions  = "/etc/frr_reloader/applied-revisions"
)

// fetchStatus assembles the externally visible status through the
// shared, testable reloader.ReadStatus (same logic the harness exercises
// via TestReadStatusFromEnv): diagnostics and history from the reloader's
// files, plus the current-proof signal comparing the published input's
// stamp with the stamp of the input the last successful reload consumed.
func fetchStatus() (Status, error) {
	st, err := reloader.ReadStatus(reloader.Files{
		Status:           statusFileName,
		LastError:        lastAppliedResult,
		RunningConfig:    runningConfig,
		AppliedRevisions: appliedRevisions,
		PublishedConfig:  configFileName,
	})
	if err != nil {
		return Status{}, err
	}
	return Status{
		updateTime:       st.UpdateTime,
		Current:          st.Current,
		LastReloadResult: st.LastReloadResult,
		AppliedRevisions: st.AppliedRevisions,
		Valid:            st.Valid,
	}, nil
}
