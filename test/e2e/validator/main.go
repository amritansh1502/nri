/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

// validator is a test plugin for e2e-testing the container update validation
// of the NRI adaptation. It plays the role of a policy validator:
//
//   - ValidateContainerAdjustment: rejects adjustments whose CPU quota
//     exceeds maxQuota.
//   - ValidateContainerUpdate: rejects updates (any cause) whose CPU quota
//     exceeds maxQuota. It logs the full context it receives: the cause, the
//     requesting plugin, the resolved pods/containers, and all consulted
//     plugins.
//   - UpdatesRejected: logs the dropped-update notifications it receives.
//
// With hangSeconds > 0 it deliberately stops answering validation requests,
// to test the fail-closed behavior of the adaptation on validator timeouts.
//
// It logs everything to /var/log/nri-validator.log (inside the kind node) and
// to stderr (the containerd journal).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sirupsen/logrus"
	"sigs.k8s.io/yaml"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
)

type config struct {
	LogFile     string `json:"logFile"`
	MaxQuota    int64  `json:"maxQuota"`
	HangSeconds int    `json:"hangSeconds"`
}

type validator struct{}

var (
	cfg = config{
		MaxQuota: 200000, // 2 CPUs, in µs per 100ms period
	}
	log = logrus.New()
	_   = stub.ConfigureInterface(&validator{})
	_   = stub.ValidateContainerAdjustmentInterface(&validator{})
	_   = stub.ValidateContainerUpdateInterface(&validator{})
	_   = stub.UpdatesRejectedInterface(&validator{})
)

// Configure parses the plugin's YAML configuration (from
// /etc/nri/conf.d/90-validator.conf inside the node).
func (v *validator) Configure(_ context.Context, cfgStr, runtimeName, runtimeVersion string) (stub.EventMask, error) {
	if cfgStr != "" {
		if err := yaml.Unmarshal([]byte(cfgStr), &cfg); err != nil {
			return 0, fmt.Errorf("failed to parse configuration: %w", err)
		}
	}
	if cfg.MaxQuota == 0 {
		cfg.MaxQuota = 200000
	}
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, fmt.Errorf("failed to open log file: %w", err)
		}
		log.SetOutput(io.MultiWriter(os.Stderr, f))
	}
	log.Infof("validator configured for runtime %s/%s: maxQuota=%d hangSeconds=%d",
		runtimeName, runtimeVersion, cfg.MaxQuota, cfg.HangSeconds)
	return 0, nil // 0 = keep the events auto-derived from implemented interfaces
}

// ValidateContainerAdjustment enforces the CPU quota policy for container
// creation (Proposal I).
func (v *validator) ValidateContainerAdjustment(_ context.Context, req *api.ValidateContainerAdjustmentRequest) error {
	log.Infof("ValidateContainerAdjustment: pod=%q container=%q ownedContainers=%d consultedPlugins=%d",
		req.GetPod().GetName(), req.GetContainer().GetName(),
		len(req.GetOwners().GetOwners()), len(req.GetPlugins()))
	if q := req.GetAdjust().GetLinux().GetResources().GetCpu().GetQuota(); q != nil {
		if q.GetValue() > cfg.MaxQuota {
			return fmt.Errorf("policy: adjusted CPU quota %d exceeds maximum of %d",
				q.GetValue(), cfg.MaxQuota)
		}
	}
	return nil
}

// ValidateContainerUpdate enforces the CPU quota policy for updates to
// already running containers, for every UpdateCause (Proposal II).
func (v *validator) ValidateContainerUpdate(_ context.Context, req *api.ValidateContainerUpdateRequest) error {
	log.Infof("ValidateContainerUpdate: cause=%s requestingPlugin=%q updates=%d resolvedPods=%d resolvedContainers=%d consultedPlugins=%d",
		req.GetCause(), req.GetRequestingPlugin(), len(req.GetUpdate()),
		len(req.GetPods()), len(req.GetContainers()), len(req.GetPlugins()))
	if cfg.HangSeconds > 0 {
		log.Infof("ValidateContainerUpdate: deliberately hanging for %d seconds", cfg.HangSeconds)
		time.Sleep(time.Duration(cfg.HangSeconds) * time.Second)
	}
	for _, u := range req.GetUpdate() {
		if q := u.GetLinux().GetResources().GetCpu().GetQuota(); q != nil && q.GetValue() > cfg.MaxQuota {
			return fmt.Errorf("policy: CPU quota %d exceeds maximum of %d for container %s",
				q.GetValue(), cfg.MaxQuota, u.GetContainerId())
		}
	}
	return nil
}

// UpdatesRejected logs the notifications about updates dropped by validation.
func (v *validator) UpdatesRejected(_ context.Context, req *api.UpdatesRejectedRequest) error {
	log.Infof("UpdatesRejected notification: %d updates, cause=%s, reason=%q",
		len(req.GetRejected()), req.GetCause(), req.GetReason())
	return nil
}

func main() {
	v := &validator{}
	// Note: no stub.WithPluginName/WithPluginIdx here. The stub takes the
	// plugin identity from the NRI_PLUGIN_NAME/NRI_PLUGIN_IDX environment
	// variables set by the runtime for pre-installed plugins, or parses it
	// from the binary name (NN-name) for external plugins. Setting it via
	// options too makes stub.New fail with "plugin ID already set" when
	// launched by the runtime.
	s, err := stub.New(v)
	if err != nil {
		log.Fatalf("failed to create plugin stub: %v", err)
	}
	if err := s.Run(context.Background()); err != nil {
		log.Fatalf("plugin exited: %v", err)
	}
}
