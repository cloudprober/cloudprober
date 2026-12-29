// Copyright 2022 The Cloudprober Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package tcp implements a TCP probe type.
package tcp

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"time"

	"github.com/cloudprober/cloudprober/common/tlsconfig"
	"github.com/cloudprober/cloudprober/internal/validators"
	"github.com/cloudprober/cloudprober/logger"
	"github.com/cloudprober/cloudprober/metrics"
	"github.com/cloudprober/cloudprober/metrics/singlerun"
	"github.com/cloudprober/cloudprober/probes/common/sched"
	"github.com/cloudprober/cloudprober/probes/options"
	configpb "github.com/cloudprober/cloudprober/probes/tcp/proto"
	"google.golang.org/protobuf/proto"
)

// Probe holds aggregate information about all probe runs, per-target.
type Probe struct {
	name string
	opts *options.Options
	c    *configpb.ProbeConf
	l    *logger.Logger

	// book-keeping params
	network          string
	tlsConfig        *tls.Config
	dialContext      func(context.Context, string, string) (net.Conn, error) // Keeps some dialing related config
	handshakeContext func(context.Context, net.Conn, *tls.Config) error
}

type probeResult struct {
	total, success      int64
	latency             metrics.LatencyValue
	connLatency         metrics.LatencyValue
	tlsHandshakeLatency metrics.LatencyValue
	validationFailure   *metrics.Map[int64]
}

func (p *Probe) newResult() sched.ProbeResult {
	result := &probeResult{}

	if p.opts.Validators != nil {
		result.validationFailure = validators.ValidationFailureMap(p.opts.Validators)
	}

	if p.opts.LatencyDist != nil {
		result.latency = p.opts.LatencyDist.CloneDist()
	} else {
		result.latency = metrics.NewFloat(0)
	}

	if p.c.GetTlsHandshake() {
		if p.opts.LatencyDist != nil {
			result.connLatency = p.opts.LatencyDist.CloneDist()
			result.tlsHandshakeLatency = p.opts.LatencyDist.CloneDist()
		} else {
			result.connLatency = metrics.NewFloat(0)
			result.tlsHandshakeLatency = metrics.NewFloat(0)
		}
	}

	return result
}

func (result *probeResult) Metrics(ts time.Time, _ int64, opts *options.Options) []*metrics.EventMetrics {
	em := metrics.NewEventMetrics(ts).
		AddMetric("total", metrics.NewInt(result.total)).
		AddMetric("success", metrics.NewInt(result.success)).
		AddMetric(opts.LatencyMetricName, result.latency.Clone()).
		AddLabel("ptype", "tcp")

	// If TLS handshake is enabled, add conn and tls_handshake latency metrics.
	if result.tlsHandshakeLatency != nil {
		em.AddMetric("connect_"+opts.LatencyMetricName, result.connLatency.Clone())
		em.AddMetric("tls_handshake_"+opts.LatencyMetricName, result.tlsHandshakeLatency.Clone())
	}

	if result.validationFailure != nil {
		em.AddMetric("validation_failure", result.validationFailure)
	}

	return []*metrics.EventMetrics{em}
}

// ValidateConfig validates the probe config without creating the probe. It's
// called by Init, and by the config test. opts should have at least the fields
// set by options.ValidateProbeConfig.
func ValidateConfig(c *configpb.ProbeConf, opts *options.Options) error {
	// tls_handshake defaults to true if tls_config is set, but it can't be
	// explicitly set to false.
	if c.GetTlsConfig() != nil && c.TlsHandshake != nil && !c.GetTlsHandshake() {
		return fmt.Errorf("tls_config is set, but tls_handshake is false")
	}
	return nil
}

// Init initializes the probe with the given params.
func (p *Probe) Init(name string, opts *options.Options) error {
	if opts.ProbeConf == nil {
		opts.ProbeConf = &configpb.ProbeConf{}
	}

	c, ok := opts.ProbeConf.(*configpb.ProbeConf)
	if !ok {
		return fmt.Errorf("not tcp probe config")
	}
	p.name = name
	p.opts = opts
	if p.l = opts.Logger; p.l == nil {
		p.l = &logger.Logger{}
	}

	p.c = c
	if p.c == nil {
		p.c = &configpb.ProbeConf{}
	}

	if err := ValidateConfig(p.c, opts); err != nil {
		return err
	}

	p.network = "tcp"
	if p.opts.IPVersion != 0 {
		p.network += strconv.Itoa(p.opts.IPVersion)
	}

	// Create a dialer for our use.
	dialer := &net.Dialer{
		Timeout:   p.opts.Timeout,
		KeepAlive: 30 * time.Second, // TCP keep-alive
	}
	if p.opts.SourceIP != nil {
		dialer.LocalAddr = &net.TCPAddr{
			IP: p.opts.SourceIP,
		}
	}
	p.dialContext = dialer.DialContext

	if p.c.GetTlsConfig() != nil {
		if p.c.TlsHandshake == nil {
			p.c.TlsHandshake = proto.Bool(true)
		}

		tlsConfig, err := tlsconfig.FromProto(p.c.GetTlsConfig())
		if err != nil {
			return fmt.Errorf("tls_config error: %v", err)
		}
		p.tlsConfig = tlsConfig
	}

	return nil
}

func (p *Probe) connectAndHandshake(ctx context.Context, addr, hostName string, result *probeResult) error {
	start := time.Now()
	conn, err := p.dialContext(ctx, p.network, addr)
	if err != nil {
		return err
	}

	if p.c.GetTlsHandshake() {
		result.connLatency.AddFloat64(time.Since(start).Seconds() / p.opts.LatencyUnit.Seconds())
		start = time.Now()

		// ServerName is required for TLS handshake. Use a per-connection copy
		// of the config, as the server name differs between targets, and
		// targets are probed concurrently.
		tlsConfig := &tls.Config{}
		if p.tlsConfig != nil {
			tlsConfig = p.tlsConfig.Clone()
		}
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = hostName
		}

		handshake := p.handshakeContext
		if handshake == nil {
			handshake = func(ctx context.Context, nc net.Conn, tlsConfig *tls.Config) error {
				return tls.Client(nc, tlsConfig).HandshakeContext(ctx)
			}
		}
		if err := handshake(ctx, conn, tlsConfig); err != nil {
			if conn != nil {
				conn.Close()
			}
			return err
		}
		result.tlsHandshakeLatency.AddFloat64(time.Since(start).Seconds() / p.opts.LatencyUnit.Seconds())
	}

	if conn != nil {
		conn.Close()
	}
	return nil
}

func (p *Probe) runProbe(ctx context.Context, runReq *sched.RunProbeForTargetRequest) {
	if runReq.Result == nil {
		runReq.Result = p.newResult()
	}

	target, result := runReq.Target, runReq.Result.(*probeResult)
	l := p.l.WithAttributes(slog.String("target", target.Name))

	result.total++

	host := target.ConnectHost()
	ipLabel := ""

	resolveFirst := false
	if p.c.ResolveFirst != nil {
		resolveFirst = p.c.GetResolveFirst()
	} else {
		resolveFirst = target.IP != nil
	}
	if resolveFirst {
		ip, err := target.Resolve(p.opts.IPVersion, p.opts.Targets)
		if err != nil {
			l.Error("resolve error: ", err.Error())
			return
		}
		host = ip.String()
		ipLabel = host
	}

	for _, al := range p.opts.AdditionalLabels {
		al.UpdateForTarget(target, ipLabel, int(p.c.GetPort()))
	}

	port := int(p.c.GetPort())
	if port == 0 {
		port = target.Port
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	start := time.Now()
	err := p.connectAndHandshake(ctx, addr, target.Host(), result)
	latency := time.Since(start)

	if p.opts.NegativeTest {
		if err == nil {
			l.Error("Negative test, but connection was successful to: ", addr)
			return
		}
		result.success++
		runReq.LastRun.Set(true, latency, nil)
		return
	}

	if err != nil {
		l.Error(err.Error())
		runReq.LastRun.Set(false, 0, err)
		return
	}
	result.success++
	result.latency.AddFloat64(latency.Seconds() / p.opts.LatencyUnit.Seconds())

	runReq.LastRun.Set(true, latency, nil)
}

// RunOnce runs the probe just once.
func (p *Probe) RunOnce(ctx context.Context) []*singlerun.ProbeRunResult {
	p.l.Info("Running TCP probe once.")
	return sched.RunOnce(ctx, p.opts, p.runProbe)
}

// Start starts and runs the probe indefinitely.
func (p *Probe) Start(ctx context.Context, dataChan chan *metrics.EventMetrics) {
	s := &sched.Scheduler{
		ProbeName:         p.name,
		DataChan:          dataChan,
		Opts:              p.opts,
		RunProbeForTarget: p.runProbe,
	}
	s.UpdateTargetsAndStartProbes(ctx)
}
