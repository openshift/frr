// SPDX-License-Identifier:Apache-2.0

package frr

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"errors"

	"github.com/go-kit/log/level"
	v1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/community"
	"github.com/metallb/frr-k8s/internal/ipfamily"
	"github.com/metallb/frr-k8s/internal/logging"
	"github.com/metallb/frr-k8s/internal/reloader"
	"k8s.io/apimachinery/pkg/util/sets"
)

var (
	configFileName      = "/etc/frr_reloader/frr.conf"
	reloaderPidFileName = "/etc/frr_reloader/reloader.pid"
	//go:embed templates/* templates/*
	templates embed.FS
)

type Config struct {
	Loglevel    Level
	Hostname    string
	Routers     []*RouterConfig
	BFDProfiles []BFDProfile
	ExtraConfig string
	// Sources maps each FRRConfiguration that contributed to this config
	// (keyed namespace/name) to its exact object identity - namespace,
	// name, UID and generation. The UID disambiguates delete-and-recreate
	// with the same name and generation. The identity is embedded as
	// comment lines inside the single reload input file, so the config
	// and its revisions are one atomically published unit; nil when no
	// FRRConfiguration applies (boot or empty config), which stays
	// distinct from any revision.
	Sources map[string]reloader.SourceRef
}

type reloadEvent struct {
	config *Config
	useOld bool
}

type RouterConfig struct {
	MyASN        uint32
	RouterID     string
	Neighbors    []*NeighborConfig
	VRF          string
	IPV4Prefixes []string
	IPV6Prefixes []string
	ImportVRFs   []string
	EVPN         *EVPNConfig
}

type BFDProfile struct {
	Name             string
	ReceiveInterval  *uint32
	TransmitInterval *uint32
	DetectMultiplier *uint32
	EchoInterval     *uint32
	EchoMode         bool
	PassiveMode      bool
	MinimumTTL       *uint32
}

type NeighborConfig struct {
	IPFamily        ipfamily.Family
	Name            string
	ASN             string
	SrcAddr         string
	Addr            string
	Iface           string
	Port            *uint16
	HoldTime        *int64
	KeepaliveTime   *int64
	ConnectTime     *int64
	Password        string
	BFDProfile      string
	GracefulRestart bool
	EBGPMultiHop    bool
	LocalASN        uint32
	VRFName         string
	Incoming        AllowedIn
	Outgoing        AllowedOut
	AlwaysBlock     []IncomingFilter
	AddressFamilies []string
	AllowAsIn       string
}

func (n *NeighborConfig) ID() string {
	id := n.Addr
	if n.Iface != "" {
		id = n.Iface
	}
	vrf := ""
	if n.VRFName != "" {
		vrf = "-" + n.VRFName
	}
	return id + vrf
}

func (n *NeighborConfig) ToAdvertisePrefixListV4() string {
	return fmt.Sprintf("%s-allowed-%s", n.ID(), "ipv4")
}

func (n *NeighborConfig) ToAdvertisePrefixListV6() string {
	return fmt.Sprintf("%s-allowed-%s", n.ID(), "ipv6")
}

type AllowedIn struct {
	All        bool
	PrefixesV4 []IncomingFilter
	PrefixesV6 []IncomingFilter
}

func (a *AllowedIn) AllPrefixes() []IncomingFilter {
	return append(a.PrefixesV4, a.PrefixesV6...)
}

type AllowedOut struct {
	PrefixesV4                     []string
	PrefixesV6                     []string
	NextHopV4                      string
	NextHopV6                      string
	LocalPrefPrefixesModifiers     []LocalPrefPrefixList
	CommunityPrefixesModifiers     []CommunityPrefixList
	AsPathPrependPrefixesModifiers []AsPathPrependPrefixList
}

func (a AllowedOut) PrefixLists() []PropertyPrefixList {
	res := make([]PropertyPrefixList, len(a.LocalPrefPrefixesModifiers)+len(a.CommunityPrefixesModifiers)+len(a.AsPathPrependPrefixesModifiers))
	for i, v := range a.LocalPrefPrefixesModifiers {
		res[i] = v
	}
	for i, v := range a.CommunityPrefixesModifiers {
		res[i+len(a.LocalPrefPrefixesModifiers)] = v
	}
	for i, v := range a.AsPathPrependPrefixesModifiers {
		res[i+len(a.LocalPrefPrefixesModifiers)+len(a.CommunityPrefixesModifiers)] = v
	}
	sort.Slice(res, func(i, j int) bool {
		return res[i].PrefixListName() < res[j].PrefixListName()
	})

	return res
}

type CommunityPrefixList struct {
	PrefixList
	Community community.BGPCommunity
}

func (pl CommunityPrefixList) SetStatement() string {
	if community.IsLarge(pl.Community) {
		return fmt.Sprintf("set large-community %s additive", pl.Community.String())
	}
	return fmt.Sprintf("set community %s additive", pl.Community.String())
}

type PrefixList struct {
	Name     string
	IPFamily string
	Prefixes sets.Set[string]
}

func (pl PrefixList) PrefixListName() string {
	return pl.Name
}

func (pl PrefixList) SortedPrefixes() []string {
	return sets.List(pl.Prefixes)
}

type LocalPrefPrefixList struct {
	PrefixList
	LocalPref uint32
}

func (pl LocalPrefPrefixList) SetStatement() string {
	return fmt.Sprintf("set local-preference %d", pl.LocalPref)
}

type AsPathPrependPrefixList struct {
	PrefixList
	PrependASN   string
	PrependCount uint8
}

func (pl AsPathPrependPrefixList) SetStatement() string {
	parts := make([]string, pl.PrependCount)
	for i := range parts {
		parts[i] = pl.PrependASN
	}
	return fmt.Sprintf("set as-path prepend %s", strings.Join(parts, " "))
}

type PropertyPrefixList interface {
	SetStatement() string
	PrefixListName() string
	SortedPrefixes() []string
}

type IncomingFilter struct {
	IPFamily ipfamily.Family
	Prefix   string
	LE       uint32
	GE       uint32
}

func (i IncomingFilter) LessThan(i1 IncomingFilter) bool {
	if i.IPFamily != i1.IPFamily {
		return i.IPFamily < i1.IPFamily
	}
	if i.Prefix != i1.Prefix {
		return i.Prefix < i1.Prefix
	}
	if i.LE != i1.LE {
		return i.LE < i1.LE
	}
	return i.GE < i1.GE
}

func (i IncomingFilter) Matcher() string {
	res := ""
	if i.LE != 0 {
		res += fmt.Sprintf(" le %d", i.LE)
	}
	if i.GE != 0 {
		res += fmt.Sprintf(" ge %d", i.GE)
	}
	return res
}

type EVPNConfig struct {
	AdvertiseVNIs *string // "Disabled" or "All"
	AdvertiseSVI  bool
	L2VNIs        []L2VNI
	L3VNI         *L3VNI
}

type VNIProperties struct {
	RD        string
	ImportRTs []string
	ExportRTs []string
}

type L2VNI struct {
	VNI uint32
	VNIProperties
}

type L3VNI struct {
	VNI uint32
	VNIProperties
	AdvertisePrefixes []string
}

// templateConfig uses the template library to template
// 'globalConfigTemplate' using 'data'.
func templateConfig(data interface{}) (string, error) {
	counterMap := map[string]int{}
	t, err := template.New("frr.tmpl").Funcs(
		template.FuncMap{
			"counter": func(counterName string) int {
				counter := counterMap[counterName]
				counter++
				counterMap[counterName] = counter
				return counter
			},
			"frrIPFamily": func(ipFamily ipfamily.Family) string {
				if ipFamily == "ipv6" {
					return "ipv6"
				}
				return "ip"
			},
			"hasAddressFamilyEVPN": func(addressFamilies []string) bool {
				return slices.Contains(addressFamilies, string(v1beta1.AddressFamilyEVPN))
			},
			"hasAdvertiseVNIsAll": func(advertiseVNIs *string) bool {
				return advertiseVNIs != nil && *advertiseVNIs == string(v1beta1.VNIAdvertisementAll)
			},
			"hasAdvertisesEVPNPrefixUnicast": func(prefixType string) bool {
				return prefixType == string(v1beta1.AdvertisePrefixUnicast)
			},
			"activateNeighborFor": func(family string, neighbourFamily ipfamily.Family, addressFamilies []string) bool {
				hasUnicast := len(addressFamilies) == 0 || slices.Contains(addressFamilies, string(v1beta1.AddressFamilyUnicast))
				return hasUnicast && (string(neighbourFamily) == family || neighbourFamily == ipfamily.DualStack)
			},
			"allowedIncomingList": func(neighbor *NeighborConfig) string {
				return fmt.Sprintf("%s-inpl-%s", neighbor.ID(), neighbor.IPFamily)
			},
			"deniedIncomingList": func(neighbor *NeighborConfig) string {
				return fmt.Sprintf("%s-denied-inpl-%s", neighbor.ID(), neighbor.IPFamily)
			},
			"mustDisableConnectedCheck": func(ipFamily ipfamily.Family, myASN uint32, asn, iface string, eBGPMultiHop bool) bool {
				// return true only for non-multihop IPv6 eBGP sessions

				if ipFamily != ipfamily.IPv6 {
					return false
				}

				if eBGPMultiHop {
					return false
				}

				if iface != "" {
					return true
				}

				// internal means we expect the session to be iBGP
				if asn == "internal" {
					return false
				}

				// external means we expect the session to be eBGP
				if asn == "external" {
					return true
				}

				// the peer's asn is not dynamic (it is a number),
				// we check if it is different than ours for eBGP
				if strconv.FormatUint(uint64(myASN), 10) != asn {
					return true
				}

				return false
			},
			"dict": func(values ...interface{}) (map[string]interface{}, error) {
				if len(values)%2 != 0 {
					return nil, errors.New("invalid dict call, expecting even number of args")
				}
				dict := make(map[string]interface{}, len(values)/2)
				for i := 0; i < len(values); i += 2 {
					key, ok := values[i].(string)
					if !ok {
						return nil, fmt.Errorf("dict keys must be strings, got %v %T", values[i], values[i])
					}
					dict[key] = values[i+1]
				}
				return dict, nil
			},
		}).ParseFS(templates, "templates/*")
	if err != nil {
		return "", err
	}

	var b bytes.Buffer
	err = t.Execute(&b, data)
	return b.String(), err
}

// writeConfigFile writes the FRR configuration file (represented as a string)
// to 'filename'. The write is atomic - a temp file in the same directory is
// renamed into place - so a concurrent reload reads either the previous or
// the new complete input, never a torn file. The published file embeds the
// source revision identities, making it the single atomically published unit
// for config and revisions alike.
func writeConfig(config string, filename string) error {
	dir := filepath.Dir(filename)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(filename)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(config); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filename)
}

// reloadConfig requests that FRR reloads the configuration file. This is
// called after updating the configuration.
var reloadConfig = func() error {
	pidFile, found := os.LookupEnv("FRR_RELOADER_PID_FILE")
	if found {
		reloaderPidFileName = pidFile
	}

	pid, err := os.ReadFile(reloaderPidFileName)
	if err != nil {
		return err
	}

	pidInt, err := strconv.Atoi(string(pid))
	if err != nil {
		return err
	}

	// send HUP signal to FRR reloader
	err = syscall.Kill(pidInt, syscall.SIGHUP)
	if err != nil {
		return err
	}

	return nil
}

// generateAndReloadConfigFile takes a 'struct Config' and, using a template,
// generates and writes a valid FRR configuration file. If this completes
// successfully it will also force FRR to reload that configuration file.
func generateAndReloadConfigFile(config *Config) error {
	l := logging.GetLogger()

	filename, found := os.LookupEnv("FRR_CONFIG_FILE")
	if found {
		configFileName = filename
	}

	configString, err := templateConfig(config)
	if err != nil {
		level.Error(l).Log("op", "reload", "error", err, "cause", "template", "config", config)
		return err
	}
	// Embed the input stamp and the source revision identities INSIDE the
	// single reload input (FRR comment lines, ignored by FRR and
	// frr-reload.py) so the config, its revisions and its publish
	// identity can never be read as a torn or mismatched set. The stamp
	// is fresh on every publish - including retries of the same config -
	// so current proof is withdrawn the moment a new input is published
	// and only restored when that exact input is fully applied. The
	// reloader snapshots this file once and feeds the same immutable copy
	// to both the syntax check and the reload, then records the embedded
	// stamp and identities only after a fully successful reload.
	configString = reloader.FormatInputStamp(time.Now().UnixNano()) + reloader.FormatHeader(config.Sources) + configString
	err = writeConfig(configString, configFileName)
	if err != nil {
		level.Error(l).Log("op", "reload", "error", err, "cause", "writeConfig", "config", config)
		return err
	}

	err = reloadConfig()
	if err != nil {
		level.Error(l).Log("op", "reload", "error", err, "cause", "reload", "config", config)
		return err
	}
	return nil
}

// debouncer takes a function that processes an Config, a channel where
// the update requests are sent, and squashes any requests coming in a given timeframe
// as a single request.
func debouncer(ctx context.Context, body func(config *Config) error,
	reload <-chan reloadEvent,
	reloadInterval time.Duration,
	failureRetryInterval time.Duration) {
	l := logging.GetLogger()
	go func() {
		var config *Config
		var timeOut <-chan time.Time
		timerSet := false
		for {
			select {
			case newCfg, ok := <-reload:
				if !ok { // the channel was closed
					return
				}
				if newCfg.useOld && config == nil {
					level.Debug(l).Log("op", "reload", "action", "ignore config", "reason", "nil config")
					continue // just ignore the event
				}
				if !newCfg.useOld && reflect.DeepEqual(newCfg.config, config) {
					level.Debug(l).Log("op", "reload", "action", "ignore config", "reason", "same config")
					continue // config hasn't changed
				}
				if !newCfg.useOld {
					config = newCfg.config
				}
				if !timerSet {
					timeOut = time.After(reloadInterval)
					timerSet = true
				}
			case <-timeOut:
				err := body(config)
				if err != nil {
					timeOut = time.After(failureRetryInterval)
					timerSet = true
					continue
				}
				timerSet = false
			case <-ctx.Done():
				return
			}
		}
	}()
}
