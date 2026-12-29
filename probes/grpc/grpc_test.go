// Copyright 2020-2023 The Cloudprober Authors.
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

package grpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tlsconfigpb "github.com/cloudprober/cloudprober/common/tlsconfig/proto"
	pb "github.com/cloudprober/cloudprober/internal/servers/grpc/proto"
	spb "github.com/cloudprober/cloudprober/internal/servers/grpc/proto"
	"github.com/cloudprober/cloudprober/internal/validators"
	validators_configpb "github.com/cloudprober/cloudprober/internal/validators/proto"
	"github.com/cloudprober/cloudprober/logger"
	"github.com/cloudprober/cloudprober/metrics"
	"github.com/cloudprober/cloudprober/metrics/testutils"
	"github.com/cloudprober/cloudprober/probes/common/sched"
	configpb "github.com/cloudprober/cloudprober/probes/grpc/proto"
	"github.com/cloudprober/cloudprober/probes/options"
	"github.com/cloudprober/cloudprober/targets"
	"github.com/cloudprober/cloudprober/targets/endpoint"
	"github.com/cloudprober/cloudprober/targets/resolver"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/reflection"
	grpcresolver "google.golang.org/grpc/resolver"
	"google.golang.org/protobuf/proto"
)

var global = struct {
	srvAddr  string
	listener *customListener
	mu       sync.RWMutex
}{}

type testServer struct {
	delay time.Duration
	msg   []byte

	// Required for all gRPC server implementations.
	spb.UnimplementedProberServer
}

type customListener struct {
	net.Listener
	connCountMu sync.Mutex
	connCount   int64
}

func (cl *customListener) Accept() (net.Conn, error) {
	conn, err := cl.Listener.Accept()
	if err == nil {
		// Increment connection counter when a new connection is accepted
		cl.connCountMu.Lock()
		cl.connCount++
		cl.connCountMu.Unlock()
	}
	return conn, err
}

func (cl *customListener) ConnCount() int64 {
	cl.connCountMu.Lock()
	c := cl.connCount
	cl.connCountMu.Unlock()
	return c
}

// Echo reflects back the incoming message.
// TODO: return error if EchoMessage is greater than maxMsgSize.
func (s *testServer) Echo(ctx context.Context, req *pb.EchoMessage) (*pb.EchoMessage, error) {
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return req, nil
}

// BlobRead returns a blob of data.
func (s *testServer) BlobRead(ctx context.Context, req *pb.BlobReadRequest) (*pb.BlobReadResponse, error) {
	return &pb.BlobReadResponse{
		Blob: s.msg[0:req.GetSize()],
	}, nil
}

// ServerStatus returns the current server status.
func (s *testServer) ServerStatus(ctx context.Context, req *pb.StatusRequest) (*pb.StatusResponse, error) {
	return &pb.StatusResponse{
		UptimeUs: proto.Int64(42),
	}, nil
}

// BlobWrite returns the size of blob in the WriteRequest. It does not operate
// on the blob.
func (s *testServer) BlobWrite(ctx context.Context, req *pb.BlobWriteRequest) (*pb.BlobWriteResponse, error) {
	return &pb.BlobWriteResponse{
		Size: proto.Int32(int32(len(req.Blob))),
	}, nil
}

// globalGRPCServer sets up runconfig and returns a gRPC server.
func globalGRPCServer(delay time.Duration) (string, error) {
	global.mu.Lock()
	defer global.mu.Unlock()

	if global.srvAddr != "" {
		return global.srvAddr, nil
	}

	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		return "", err
	}

	// Wrap the listener with our custom listener
	customLis := &customListener{Listener: ln}

	grpcSrv := grpc.NewServer()
	reflection.Register(grpcSrv) // Enable reflection

	srv := &testServer{delay: delay, msg: make([]byte, 1024)}
	spb.RegisterProberServer(grpcSrv, srv)
	go grpcSrv.Serve(customLis)

	// Make sure that the server is up before running
	time.Sleep(time.Second * 2)
	global.srvAddr = ln.Addr().String()
	global.listener = customLis
	return global.srvAddr, nil
}

// TestGRPCSuccess tests probe output on success.
// 2 connections, 1 probe/sec/conn, stats exported every 5 sec
//
//	=> 5-10 results/interval. Test looks for minimum of 7 results.
func TestGRPCSuccess(t *testing.T) {
	interval, timeout := 100*time.Millisecond, 100*time.Millisecond
	addr, err := globalGRPCServer(timeout / 2)
	if err != nil {
		t.Fatalf("Error initializing global config: %v", err)
	}

	tests := []struct {
		name            string
		validationRegex string
		noConnReuse     bool
		method          *configpb.ProbeConf_MethodType
	}{
		{
			name:            "echo",
			method:          configpb.ProbeConf_ECHO.Enum(),
			validationRegex: "blob:.*",
		},
		{
			name:            "echo_no_conn_reuse",
			noConnReuse:     true,
			method:          configpb.ProbeConf_ECHO.Enum(),
			validationRegex: "blob:.*",
		},
		{
			name:   "blob_read_regex",
			method: configpb.ProbeConf_READ.Enum(),
		},
		{
			name:   "blob_write",
			method: configpb.ProbeConf_WRITE.Enum(),
		},
		{
			name:            "generic_request",
			method:          configpb.ProbeConf_GENERIC.Enum(),
			validationRegex: "^cloudprober.servers.grpc.Prober,grpc.reflection.v1.ServerReflection,grpc.reflection.v1alpha.ServerReflection$",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startCount := global.listener.ConnCount()
			iters := 5
			statsExportInterval := time.Duration(iters) * interval

			probeOpts := &options.Options{
				Targets:             targets.StaticTargets(addr),
				Interval:            interval,
				Timeout:             timeout,
				Logger:              &logger.Logger{},
				StatsExportInterval: statsExportInterval,
			}

			if tt.validationRegex != "" {
				cfg := []*validators_configpb.Validator{
					{
						Name: "regex",
						Type: &validators_configpb.Validator_Regex{
							Regex: tt.validationRegex,
						},
					},
				}
				probeOpts.Validators, _ = validators.Init(cfg)
			}

			cfg := &configpb.ProbeConf{
				NumConns:          proto.Int32(2),
				Method:            tt.method,
				InsecureTransport: proto.Bool(true),
			}

			if tt.noConnReuse {
				cfg.DisableReuseConn = proto.Bool(true)
			}

			if tt.method.String() == "GENERIC" {
				cfg.Request = &configpb.GenericRequest{
					RequestType: &configpb.GenericRequest_ListServices{
						ListServices: true,
					},
				}
			}

			probeOpts.ProbeConf = cfg

			p := &Probe{}
			p.Init("grpc-success", probeOpts)
			dataChan := make(chan *metrics.EventMetrics, 5)
			ctx, cancel := context.WithCancel(context.Background())

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				p.Start(ctx, dataChan)
			}()

			expectedLabels := map[string]string{"ptype": "grpc", "dst": addr, "probe": "grpc-success"}

			ems, err := testutils.MetricsFromChannel(dataChan, 2, 1500*time.Millisecond)
			if err != nil || len(ems) != 2 {
				t.Error(err)
			}

			for i, em := range ems {
				expectedMinCount := int64((i + 1) * (iters + 1))
				assert.GreaterOrEqual(t, em.Metric("total").(*metrics.Int).Int64(), expectedMinCount, "message#: %d, total, em: %s", i, em.String())
				assert.GreaterOrEqual(t, em.Metric("success").(*metrics.Int).Int64(), expectedMinCount, "message#: %d, success, em: %s", i, em.String())
				gotLabels := make(map[string]string)
				for _, k := range em.LabelsKeys() {
					gotLabels[k] = em.Label(k)
				}
				assert.Equal(t, expectedLabels, gotLabels)
			}

			endCount := global.listener.ConnCount()
			baseWantEndCount := startCount + int64(cfg.GetNumConns())
			if !tt.noConnReuse {
				assert.Equal(t, baseWantEndCount, endCount, "conn count mismatch")
			} else {
				minEndCount := baseWantEndCount + int64(iters)*int64(cfg.GetNumConns())
				assert.GreaterOrEqual(t, endCount, minEndCount, "conn count mismatch")
			}

			cancel()
			wg.Wait()
		})
	}
}

// TestConnectFailures attempts to connect to localhost:9 (discard port) and
// checks that stats are exported once every connect timeout.
// 2 connections, 0.5 connect attempt/sec/conn, stats exported every 6 sec
//
//	=> 3 - 6 connect errors/sec. Test looks for minimum of 4 attempts.
func TestConnectFailures(t *testing.T) {
	// This test is super unreliable on CI. We should consider it disabling it
	// for all platforms.
	if runtime.GOOS == "darwin" && os.Getenv("CI") == "true" {
		t.Skip("Skipping connect failure test on macos for CI")
	}
	interval, timeout := 100*time.Millisecond, 100*time.Millisecond
	addr := "localhost:9"

	numIntervals := 3
	// we wait for numIntervals * interval before checking the results.
	// there will be about numIntervals-1 attempts in this period.
	statsExportInterval := time.Duration(numIntervals) * interval

	probeOpts := &options.Options{
		Targets:  targets.StaticTargets(addr),
		Interval: interval,
		Timeout:  timeout,
		ProbeConf: &configpb.ProbeConf{
			NumConns:          proto.Int32(2),
			InsecureTransport: proto.Bool(true),
		},
		Logger:              &logger.Logger{},
		StatsExportInterval: statsExportInterval,
	}
	p := &Probe{}
	p.Init("grpc-connectfail", probeOpts)
	dataChan := make(chan *metrics.EventMetrics, 5)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.Start(ctx, dataChan)
	}()

	ems, err := testutils.MetricsFromChannel(dataChan, 2, 1500*time.Millisecond)
	if err != nil || len(ems) != 2 {
		t.Errorf("Err: %v", err)
	}

	for i, em := range ems {
		// Since connect attempt is made every "interval", we expect at least
		// numIntervals-1 attempts in first EM, 2*(numIntervals-1) in next.
		expectedMinCount := int64((i+1)*numIntervals - 1)
		assert.GreaterOrEqual(t, em.Metric("total").(*metrics.Int).Int64(), expectedMinCount, "message#: %d, total, em: %s", i, em.String())
		assert.GreaterOrEqual(t, em.Metric("connecterrors").(*metrics.Int).Int64(), expectedMinCount, "message#: %d, connecterrors, em: %s", i, em.String())
		// 0 success
		assert.Equal(t, int64(0), em.Metric("success").(*metrics.Int).Int64(), "message#: %d, success, em: %s", i, em.String())
	}

	cancel()
	wg.Wait()
}

func TestProbeTimeouts(t *testing.T) {
	interval, timeout := 100*time.Millisecond, 10*time.Millisecond

	addr, err := globalGRPCServer(timeout * 2)
	if err != nil {
		t.Fatalf("Error initializing global config: %v", err)
	}

	iters := 5
	statsExportInterval := time.Duration(iters) * interval

	probeOpts := &options.Options{
		Targets:  targets.StaticTargets(addr),
		Interval: interval,
		Timeout:  timeout,
		ProbeConf: &configpb.ProbeConf{
			NumConns:          proto.Int32(1),
			InsecureTransport: proto.Bool(true),
		},
		Logger:              &logger.Logger{},
		LatencyUnit:         time.Millisecond,
		StatsExportInterval: statsExportInterval,
	}

	p := &Probe{}
	p.Init("grpc-reqtimeout", probeOpts)
	dataChan := make(chan *metrics.EventMetrics, 5)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.Start(ctx, dataChan)
	}()

	ems, err := testutils.MetricsFromChannel(dataChan, 2, 3*statsExportInterval)
	if err != nil || len(ems) != 2 {
		t.Errorf("Err: %v", err)
	}

	for i, em := range ems {
		expectedMinCount := int64((i + 1) * (iters/2 + 1))
		assert.GreaterOrEqual(t, em.Metric("total").(*metrics.Int).Int64(), expectedMinCount, "message#: %d, total, em: %s", i, em.String())
		// 0 success
		assert.Equal(t, int64(0), em.Metric("success").(*metrics.Int).Int64(), "message#: %d, success, em: %s", i, em.String())
	}

	cancel()
	wg.Wait()
}

type testTargets struct {
	r resolver.Resolver

	start        time.Time
	startTargets []endpoint.Endpoint

	switchDur   time.Duration
	nextTargets []endpoint.Endpoint
}

func newTargets(startTargets, nextTargets []endpoint.Endpoint, switchDur time.Duration) targets.Targets {
	return &testTargets{r: resolver.New(), startTargets: startTargets, nextTargets: nextTargets, start: time.Now(), switchDur: switchDur}
}

func (t *testTargets) ListEndpoints() []endpoint.Endpoint {
	if time.Since(t.start) > t.switchDur {
		return t.nextTargets
	}
	return t.startTargets
}

func (t *testTargets) Resolve(name string, ipVer int) (net.IP, error) {
	return t.r.Resolve(name, ipVer)
}

func TestDropConnOnError(t *testing.T) {
	tests := []struct {
		name          string
		method        configpb.ProbeConf_MethodType
		serverDelay   time.Duration
		wantSuccess   int64
		wantConnCount int64
	}{
		{
			name:          "success_reuses_conn",
			method:        configpb.ProbeConf_ECHO,
			wantSuccess:   2,
			wantConnCount: 1,
		},
		{
			name:          "timeout_drops_conn",
			method:        configpb.ProbeConf_ECHO,
			serverDelay:   200 * time.Millisecond,
			wantSuccess:   0,
			wantConnCount: 2,
		},
		{
			name:          "generic_success_reuses_conn",
			method:        configpb.ProbeConf_GENERIC,
			wantSuccess:   2,
			wantConnCount: 1,
		},
		{
			name:          "generic_timeout_drops_conn",
			method:        configpb.ProbeConf_GENERIC,
			serverDelay:   200 * time.Millisecond,
			wantSuccess:   0,
			wantConnCount: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "localhost:0")
			if err != nil {
				t.Fatalf("Error creating listener: %v", err)
			}
			lis := &customListener{Listener: ln}
			grpcSrv := grpc.NewServer()
			spb.RegisterProberServer(grpcSrv, &testServer{delay: tt.serverDelay})
			reflection.Register(grpcSrv)
			go grpcSrv.Serve(lis)
			defer grpcSrv.Stop()

			timeout := 50 * time.Millisecond
			p := &Probe{}
			if err := p.Init("grpc-dropconn", &options.Options{
				Targets: targets.StaticTargets(ln.Addr().String()),
				Timeout: timeout,
				ProbeConf: &configpb.ProbeConf{
					Method:            tt.method.Enum(),
					NumConns:          proto.Int32(1),
					InsecureTransport: proto.Bool(true),
					Request: &configpb.GenericRequest{
						RequestType: &configpb.GenericRequest_CallServiceMethod{
							CallServiceMethod: "cloudprober.servers.grpc.Prober.Echo",
						},
						Body: proto.String(`{"blob": "test"}`),
					},
				},
				Logger:      &logger.Logger{},
				LatencyUnit: time.Millisecond,
			}); err != nil {
				t.Fatalf("Init error: %v", err)
			}

			runReq := &sched.RunProbeForTargetRequest{Target: p.targets[0]}
			for range 2 {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				p.runProbeForTargetAndConnIndex(ctx, runReq)
				cancel()
			}

			result := runReq.Result.(*probeRunResult)
			assert.Equal(t, int64(2), result.total.Int64(), "total")
			assert.Equal(t, tt.wantSuccess, result.success.Int64(), "success")
			assert.Equal(t, tt.wantConnCount, lis.ConnCount(), "connection count")
		})
	}
}

func TestTargets(t *testing.T) {
	interval, timeout := 100*time.Millisecond, 100*time.Millisecond

	addr, err := globalGRPCServer(timeout / 2)
	if err != nil {
		t.Fatalf("Error initializing global config: %v", err)
	}

	// Target discovery changes from good to bad targets after 2 statsExports.
	// And probe continues for 10 more stats exports.
	statsExportInterval := 1 * interval
	probeRunTime := 12 * interval

	TargetsUpdateInterval = 2 * interval
	badTargets := targets.StaticTargets("localhost:1,localhost:2").ListEndpoints()
	goodTargets := targets.StaticTargets(addr).ListEndpoints()
	// This targets switches from bad targets to good targets after 1 interval.
	tgts := newTargets(goodTargets, badTargets, TargetsUpdateInterval-interval)

	probeOpts := &options.Options{
		Targets:             tgts,
		Timeout:             timeout,
		Interval:            interval,
		ProbeConf:           &configpb.ProbeConf{NumConns: proto.Int32(2)},
		LatencyUnit:         time.Millisecond,
		StatsExportInterval: statsExportInterval,
	}

	p := &Probe{}
	p.Init("grpc", probeOpts)
	p.dialOpts = append(p.dialOpts, grpc.WithBlock())
	dataChan := make(chan *metrics.EventMetrics, 10)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		p.Start(ctx, dataChan)
	}()

	ems, err := testutils.MetricsFromChannel(dataChan, 12, probeRunTime)
	if err != nil {
		t.Fatalf("Error retrieving metrics: %v", err)
	}
	mmap := testutils.MetricsMapByTarget(ems)

	sumIntMetrics := func(mv []metrics.Value) int64 {
		sum := metrics.NewInt(0)
		for _, v := range mv {
			sum.Add(v)
		}
		return sum.Int64()
	}

	connErrTargets := make(map[string]int64)
	connErrIterCount := 0
	for target, vals := range mmap.Filter("connecterrors") {
		s := sumIntMetrics(vals)
		if s > 0 {
			connErrTargets[target] = s
		}
		if len(vals) > connErrIterCount {
			connErrIterCount = len(vals)
		}
	}

	successTargets := make(map[string]int64)
	successIterCount := 0
	for target, vals := range mmap.Filter("success") {
		s := sumIntMetrics(vals)
		if s > 0 {
			successTargets[target] = s
			if connErrTargets[target] > 0 {
				t.Errorf("Target %s has both success and failures.", target)
			}
			if len(vals) > successIterCount {
				successIterCount = len(vals)
			}
		}
	}

	assert.GreaterOrEqual(t, len(successTargets), 0, "zero targets with success, want at least one.")
	assert.GreaterOrEqual(t, len(connErrTargets), 0, "zero targets with conn errors, want at least one.")
	if successIterCount >= connErrIterCount {
		t.Errorf("Got successIters(%d) >= connErrIters(%d), want '<'.", successIterCount, connErrIterCount)
	}

	cancel()
	wg.Wait()
}

func TestHealthCheckProbe(t *testing.T) {
	response := map[string]grpc_health_v1.HealthCheckResponse_ServingStatus{
		"service-A": grpc_health_v1.HealthCheckResponse_SERVING,
		"service-B": grpc_health_v1.HealthCheckResponse_NOT_SERVING,
	}
	tests := []struct {
		service      string
		ignoreStatus bool
		wantErr      bool
		errText      string
	}{
		{
			service: "service-A",
		},
		{
			service: "service-B",
			wantErr: true,
			errText: "NOT_SERVING",
		},
		{
			service:      "service-B",
			ignoreStatus: true,
			wantErr:      false,
		},
		{
			service: "service-err",
			wantErr: true,
			errText: "service-err",
		},
		{
			service:      "service-err",
			ignoreStatus: true,
			wantErr:      true,
			errText:      "service-err",
		},
	}

	for _, test := range tests {
		t.Run(fmt.Sprintf("%s-ignoreStatus:%v", test.service, test.ignoreStatus), func(t *testing.T) {
			p := &Probe{
				c: &configpb.ProbeConf{
					HealthCheckIgnoreStatus: proto.Bool(test.ignoreStatus),
					HealthCheckService:      proto.String(test.service),
				},
			}

			p.healthCheckFunc = func() (*grpc_health_v1.HealthCheckResponse, error) {
				if test.service == "service-err" {
					return nil, errors.New(test.service)
				}
				return &grpc_health_v1.HealthCheckResponse{
					Status: response[test.service],
				}, nil
			}

			_, err := p.healthCheckProbe(context.Background(), nil, nil)
			if err != nil && !test.wantErr {
				t.Errorf("Unexpected error: %v", err)
				return
			}
			if err == nil && test.wantErr {
				t.Error("Expected error but got none")
				return
			}
			if test.errText != "" && !strings.Contains(err.Error(), test.errText) {
				t.Errorf("Error (%s) doesn't contain expected error text (%s)", err.Error(), test.errText)
			}
		})
	}
}

func TestTransportCreds(t *testing.T) {
	tests := []struct {
		name     string
		c        *configpb.ProbeConf
		wantInfo string
		wantErr  bool
	}{
		{
			name:     "no transport config",
			c:        &configpb.ProbeConf{},
			wantInfo: "",
		},
		{
			name: "insecure_transport",
			c: &configpb.ProbeConf{
				InsecureTransport: proto.Bool(true),
			},
			wantInfo: "insecure",
		},
		{
			name: "tls_transport",
			c: &configpb.ProbeConf{
				TlsConfig: &tlsconfigpb.TLSConfig{},
			},
			wantInfo: "tls",
		},
		{
			name: "alts_transport",
			c: &configpb.ProbeConf{
				AltsConfig: &configpb.ProbeConf_ALTSConfig{},
			},
			wantInfo: "alts",
		},
		{
			name: "error_tls_and_alts_transport",
			c: &configpb.ProbeConf{
				TlsConfig:  &tlsconfigpb.TLSConfig{},
				AltsConfig: &configpb.ProbeConf_ALTSConfig{},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Probe{
				c: tt.c,
			}
			got, err := p.transportCredentials()
			if (err != nil) != tt.wantErr {
				t.Errorf("Probe.getTransportCreds() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantInfo == "" {
				return
			}
			assert.Equal(t, tt.wantInfo, got.Info().SecurityProtocol)
		})
	}
}

func TestConnectionString(t *testing.T) {
	tests := []struct {
		name   string
		probe  *Probe
		target endpoint.Endpoint
		want   string
	}{
		{
			name: "hostname_only",
			probe: &Probe{
				c:    &configpb.ProbeConf{},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{Name: "example.com"},
			want:   "dns:///example.com",
		},
		{
			name: "hostname_with_custom_port",
			probe: &Probe{
				c: &configpb.ProbeConf{
					Port: proto.Int32(8080),
				},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{Name: "example.com"},
			want:   "dns:///example.com:8080",
		},
		{
			name: "hostname_with_target_port",
			probe: &Probe{
				c:    &configpb.ProbeConf{},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{Name: "example.com", Port: 9000},
			want:   "dns:///example.com:9000",
		},
		{
			name: "ip_address",
			probe: &Probe{
				c:    &configpb.ProbeConf{},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{
				Name: "example.com",
				IP:   net.ParseIP("192.0.2.1"),
			},
			want: "dns:///192.0.2.1",
		},
		{
			name: "host_label",
			probe: &Probe{
				c:    &configpb.ProbeConf{},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{
				Name:   "frontend",
				Labels: map[string]string{endpoint.HostLabel: "lb.example.com"},
			},
			want: "dns:///lb.example.com",
		},
		{
			name: "ip_address_with_version_mismatch",
			probe: &Probe{
				c: &configpb.ProbeConf{},
				opts: &options.Options{
					IPVersion: 6,
				},
			},
			target: endpoint.Endpoint{
				Name: "example.com",
				IP:   net.ParseIP("192.0.2.1"),
			},
			want: "dns:///example.com",
		},
		{
			name: "with_uri_scheme",
			probe: &Probe{
				c: &configpb.ProbeConf{
					UriScheme: proto.String("xds:///"),
				},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{Name: "example.com"},
			want:   "xds:///example.com",
		},
		{
			name: "ipv6_address",
			probe: &Probe{
				c:    &configpb.ProbeConf{},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{
				Name: "example.com",
				IP:   net.ParseIP("2001:db8::1"),
			},
			want: "dns:///2001:db8::1",
		},
		{
			name: "ipv6_address_with_port",
			probe: &Probe{
				c: &configpb.ProbeConf{
					Port: proto.Int32(8443),
				},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{
				Name: "example.com",
				IP:   net.ParseIP("2001:db8::1"),
			},
			want: "dns:///[2001:db8::1]:8443",
		},
		{
			name: "connect_to_hostname",
			probe: &Probe{
				c: &configpb.ProbeConf{
					Port: proto.Int32(443),
				},
				opts: &options.Options{},
			},
			target: endpoint.Endpoint{
				Name:      "api.example.com",
				ConnectTo: "origin.internal.example.com",
			},
			want: "dns:///origin.internal.example.com:443",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.probe.l == nil {
				tt.probe.l = &logger.Logger{}
			}
			got := tt.probe.connectionString(tt.target)
			if got != tt.want {
				t.Errorf("Probe.connectionString() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunOnce(t *testing.T) {
	addr, err := globalGRPCServer(0)
	if err != nil {
		t.Fatalf("Error initializing global config: %v", err)
	}

	tests := []struct {
		name        string
		target      string
		numConns    int32
		wantSuccess bool
		wantNil     bool // expect nil result (unsupported config)
	}{
		{
			name:        "success",
			target:      addr,
			numConns:    1,
			wantSuccess: true,
		},
		{
			name:        "connect_failure",
			target:      "localhost:1",
			numConns:    1,
			wantSuccess: false,
		},
		{
			name:     "num_conns_gt_1",
			target:   addr,
			numConns: 2,
			wantNil:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probeOpts := &options.Options{
				Targets: targets.StaticTargets(tt.target),
				Timeout: 2 * time.Second,
				ProbeConf: &configpb.ProbeConf{
					NumConns:          proto.Int32(tt.numConns),
					InsecureTransport: proto.Bool(true),
				},
				Logger:      &logger.Logger{},
				LatencyUnit: time.Millisecond,
			}

			p := &Probe{}
			if err := p.Init("grpc-runonce", probeOpts); err != nil {
				t.Fatalf("Init error: %v", err)
			}

			results := p.RunOnce(context.Background())

			if tt.wantNil {
				assert.Nil(t, results, "expected nil results for unsupported config")
				return
			}

			assert.Equal(t, 1, len(results), "expected 1 result")
			r := results[0]
			assert.Equal(t, tt.wantSuccess, r.Success, "success mismatch")

			if tt.wantSuccess {
				assert.True(t, r.Latency > 0, "expected non-zero latency")
				assert.Nil(t, r.Error, "expected no error")
				assert.NotNil(t, r.Metrics, "expected metrics")
			} else {
				assert.NotNil(t, r.Error, "expected error for failed probe")
			}
		})
	}
}

func TestDefaultServiceConfig(t *testing.T) {
	tests := []struct {
		name                     string
		probeConf                *configpb.ProbeConf
		expectedServiceConfigStr string
	}{
		{
			name: "default_load_balancing_config",
			probeConf: &configpb.ProbeConf{
				DefaultLbConfig: proto.String(`[{"round_robin":{}}]`),
			},
			expectedServiceConfigStr: `{"loadBalancingConfig":[{"round_robin":{}}]}`,
		},
		{
			name: "uri_scheme_grpclb",
			probeConf: &configpb.ProbeConf{
				UriScheme: proto.String("grpclb"),
			},
			expectedServiceConfigStr: `{"loadBalancingConfig":[{"grpclb":{"childPolicy":[{"pick_first":{}}]}}]}`,
		},
		{
			name:                     "no_config",
			probeConf:                &configpb.ProbeConf{},
			expectedServiceConfigStr: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Probe{
				c: tt.probeConf,
			}
			got := p.defaultServiceConfig()
			if got != tt.expectedServiceConfigStr {
				t.Errorf("defaultServiceConfig() = %v, want %v", got, tt.expectedServiceConfigStr)
			}
		})
	}
}

type staticAddrResolverBuilder struct {
	scheme   string
	addr     string
	mu       sync.Mutex
	endpoint string
}

func (b *staticAddrResolverBuilder) Build(target grpcresolver.Target, cc grpcresolver.ClientConn, _ grpcresolver.BuildOptions) (grpcresolver.Resolver, error) {
	b.mu.Lock()
	b.endpoint = target.Endpoint()
	b.mu.Unlock()
	cc.UpdateState(grpcresolver.State{
		Addresses: []grpcresolver.Address{{Addr: b.addr}},
	})
	return noopResolver{}, nil
}

func (b *staticAddrResolverBuilder) Scheme() string { return b.scheme }

type noopResolver struct{}

func (noopResolver) ResolveNow(grpcresolver.ResolveNowOptions) {}
func (noopResolver) Close()                                      {}

type authorityCaptureServer struct {
	grpc_health_v1.UnimplementedHealthServer
	mu        sync.Mutex
	authority string
	sni       string
}

func (s *authorityCaptureServer) Check(ctx context.Context, _ *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get(":authority"); len(vals) > 0 {
			s.authority = vals[0]
		}
	}
	if p, ok := peer.FromContext(ctx); ok && p.AuthInfo != nil {
		if tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			s.sni = tlsInfo.State.ServerName
		}
	}
	return &grpc_health_v1.HealthCheckResponse{
		Status: grpc_health_v1.HealthCheckResponse_SERVING,
	}, nil
}

func selfSignedTLSCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey error: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"example.com", "override.example.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate error: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
}

func TestAuthorityAndSNI(t *testing.T) {
	tests := []struct {
		name          string
		target        string
		ep            *endpoint.Endpoint
		probeConf     *configpb.ProbeConf
		useTLS        bool
		wantEndpoint  string
		wantAuthority string
		wantSNI       string
	}{
		{
			name:   "default_port_no_tls",
			target: "example.com",
			probeConf: &configpb.ProbeConf{
				Method:            configpb.ProbeConf_HEALTH_CHECK.Enum(),
				InsecureTransport: proto.Bool(true),
			},
			wantAuthority: "example.com",
		},
		{
			name:   "default_port_with_tls",
			target: "example.com",
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantAuthority: "example.com",
			wantSNI:       "example.com",
		},
		{
			name:   "explicit_target_port",
			target: "example.com:8443",
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantAuthority: "example.com:8443",
			wantSNI:       "example.com",
		},
		{
			name:   "probe_level_port",
			target: "example.com",
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				Port:   proto.Int32(9090),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantAuthority: "example.com:9090",
			wantSNI:       "example.com",
		},
		{
			name:   "tls_server_name_override",
			target: "example.com",
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
					ServerName:            proto.String("override.example.com"),
				},
			},
			useTLS:        true,
			wantAuthority: "override.example.com",
			wantSNI:       "override.example.com",
		},
		{
			name:   "connect_to_hostname_default_port",
			target: "example.com",
			ep: &endpoint.Endpoint{
				Name:      "example.com",
				ConnectTo: "origin.internal.example.com",
			},
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantEndpoint:  "origin.internal.example.com",
			wantAuthority: "example.com",
			wantSNI:       "example.com",
		},
		{
			name:   "connect_to_hostname_explicit_target_port",
			target: "example.com",
			ep: &endpoint.Endpoint{
				Name:      "example.com",
				Port:      8443,
				ConnectTo: "origin.internal.example.com",
			},
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantEndpoint:  "origin.internal.example.com:8443",
			wantAuthority: "example.com:8443",
			wantSNI:       "example.com",
		},
		{
			name:   "connect_to_ip_with_probe_port",
			target: "example.com",
			ep: &endpoint.Endpoint{
				Name:      "example.com",
				ConnectTo: "127.0.0.1",
			},
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				Port:   proto.Int32(9090),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
				},
			},
			useTLS:        true,
			wantEndpoint:  "127.0.0.1:9090",
			wantAuthority: "example.com:9090",
			wantSNI:       "example.com",
		},
		{
			name:   "connect_to_dials_override_with_tls_server_name",
			target: "example.com",
			ep: &endpoint.Endpoint{
				Name:      "example.com",
				ConnectTo: "origin.internal.example.com",
			},
			probeConf: &configpb.ProbeConf{
				Method: configpb.ProbeConf_HEALTH_CHECK.Enum(),
				TlsConfig: &tlsconfigpb.TLSConfig{
					DisableCertValidation: proto.Bool(true),
					ServerName:            proto.String("override.example.com"),
				},
			},
			useTLS:        true,
			wantEndpoint:  "origin.internal.example.com",
			wantAuthority: "override.example.com",
			wantSNI:       "override.example.com",
		},
	}

	cert := selfSignedTLSCert(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("net.Listen error: %v", err)
			}
			var srvOpts []grpc.ServerOption
			if tt.useTLS {
				srvOpts = append(srvOpts, grpc.Creds(credentials.NewTLS(&tls.Config{
					Certificates: []tls.Certificate{cert},
				})))
			}
			grpcSrv := grpc.NewServer(srvOpts...)
			captureSrv := &authorityCaptureServer{}
			grpc_health_v1.RegisterHealthServer(grpcSrv, captureSrv)
			go grpcSrv.Serve(ln)
			defer grpcSrv.Stop()

			p := &Probe{}
			if err := p.Init("grpc-authority", &options.Options{
				Targets:     targets.StaticTargets(tt.target),
				Timeout:     2 * time.Second,
				ProbeConf:   tt.probeConf,
				Logger:      &logger.Logger{},
				LatencyUnit: time.Millisecond,
			}); err != nil {
				t.Fatalf("Init error: %v", err)
			}
			// Route the default dns:/// scheme to the local test server while
			// preserving grpc-go's default :authority and SNI derivation.
			resBuilder := &staticAddrResolverBuilder{
				scheme: "dns",
				addr:   ln.Addr().String(),
			}
			p.dialOpts = append(p.dialOpts, grpc.WithResolvers(resBuilder))

			tgt := p.targets[0]
			if tt.ep != nil {
				tgt = *tt.ep
			}
			runReq := &sched.RunProbeForTargetRequest{Target: tgt}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			p.runProbeForTargetAndConnIndex(ctx, runReq)

			result := runReq.Result.(*probeRunResult)
			assert.Equal(t, int64(1), result.success.Int64(), "expected probe to succeed")

			if tt.wantEndpoint != "" {
				resBuilder.mu.Lock()
				gotEndpoint := resBuilder.endpoint
				resBuilder.mu.Unlock()
				assert.Equal(t, tt.wantEndpoint, gotEndpoint, "dialed target endpoint mismatch")
			}

			captureSrv.mu.Lock()
			gotAuthority, gotSNI := captureSrv.authority, captureSrv.sni
			captureSrv.mu.Unlock()

			assert.Equal(t, tt.wantAuthority, gotAuthority, ":authority mismatch")
			assert.Equal(t, tt.wantSNI, gotSNI, "TLS SNI mismatch")
		})
	}
}
