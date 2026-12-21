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

// mutator is a test plugin for e2e-testing the container update validation
// of the NRI adaptation. It plays the role of a mutating plugin whose
// behavior is steered by the annotation 'nri-e2e.test/mode' on the pod it
// receives requests for:
//
//   - create-reject:     bundle a policy-violating update into CreateContainer
//   - update-reject:     bundle a policy-violating update into UpdateContainer
//   - stop-reject:       bundle a policy-violating update into StopContainer
//   - unsolicited-reject: make a policy-violating unsolicited update request
//   - unsolicited-ok:    make a policy-compliant unsolicited update request
//   - unknown-ctr:       make an unsolicited update for a non-existent container
//
// In addition, if 'syncViolate: true' is set in its configuration, it returns
// a policy-violating reconciliation batch from Synchronize.
//
// It also implements UpdatesRejected, logging notifications about updates
// dropped by validation. It logs everything to /var/log/nri-mutator.log
// (inside the kind node) and to stderr (which ends up in the containerd
// journal).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
	"sigs.k8s.io/yaml"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
)

const (
	// modeAnnotation steers the behavior of this plugin per pod.
	modeAnnotation = "nri-e2e.test/mode"

	// violatingQuota exceeds the validator's policy (2 CPUs).
	violatingQuota = int64(400000) // 4 CPUs, in µs per 100ms period
	// okQuota is within the validator's policy.
	okQuota = int64(100000) // 1 CPU
)

type config struct {
	LogFile     string `json:"logFile"`
	TargetName  string `json:"targetName"`
	SyncViolate bool   `json:"syncViolate"`
}

type mutator struct {
	stub stub.Stub
	mask stub.EventMask

	sync.Mutex
	targetID string
}

var (
	cfg = config{
		TargetName: "target",
	}
	log = logrus.New()
	_   = stub.ConfigureInterface(&mutator{})
)

// Configure parses the plugin's YAML configuration (from
// /etc/nri/conf.d/10-mutator.conf inside the node).
func (m *mutator) Configure(_ context.Context, cfgStr, runtimeName, runtimeVersion string) (stub.EventMask, error) {
	if cfgStr != "" {
		if err := yaml.Unmarshal([]byte(cfgStr), &cfg); err != nil {
			return 0, fmt.Errorf("failed to parse configuration: %w", err)
		}
	}
	if cfg.TargetName == "" {
		cfg.TargetName = "target"
	}
	if cfg.LogFile != "" {
		f, err := os.OpenFile(cfg.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, fmt.Errorf("failed to open log file: %w", err)
		}
		log.SetOutput(io.MultiWriter(os.Stderr, f))
	}
	log.Infof("mutator configured for runtime %s/%s: targetName=%q syncViolate=%v",
		runtimeName, runtimeVersion, cfg.TargetName, cfg.SyncViolate)
	return 0, nil // 0 = keep the events auto-derived from implemented interfaces
}

// Synchronize records running containers and optionally returns a violating
// reconciliation batch (UpdateCause_UPDATE_CAUSE_SYNCHRONIZE in validation).
func (m *mutator) Synchronize(_ context.Context, pods []*api.PodSandbox, ctrs []*api.Container) ([]*api.ContainerUpdate, error) {
	m.recordTargets(ctrs)
	log.Infof("Synchronize: %d pods, %d containers, target=%q", len(pods), len(ctrs), m.getTarget())
	if cfg.SyncViolate && m.getTarget() != "" {
		log.Infof("Synchronize: returning violating reconciliation update for %s", m.getTarget())
		return []*api.ContainerUpdate{newUpdate(m.getTarget(), violatingQuota)}, nil
	}
	return nil, nil
}

// CreateContainer bundles a violating update into container creation
// (UpdateCause_UPDATE_CAUSE_CREATE in validation).
func (m *mutator) CreateContainer(_ context.Context, pod *api.PodSandbox, ctr *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	m.maybeRecordTarget(ctr)
	mode := pod.GetAnnotations()[modeAnnotation]
	log.Infof("CreateContainer: pod=%q container=%q mode=%q target=%q",
		pod.GetName(), ctr.GetName(), mode, m.getTarget())
	if mode == "create-reject" && m.getTarget() != "" {
		log.Infof("CreateContainer: bundling violating update for target %s", m.getTarget())
		return nil, []*api.ContainerUpdate{newUpdate(m.getTarget(), violatingQuota)}, nil
	}
	return nil, nil, nil
}

// UpdateContainer bundles a violating update into an update request
// (UpdateCause_UPDATE_CAUSE_UPDATE in validation).
func (m *mutator) UpdateContainer(_ context.Context, pod *api.PodSandbox, ctr *api.Container, res *api.LinuxResources) ([]*api.ContainerUpdate, error) {
	mode := pod.GetAnnotations()[modeAnnotation]
	log.Infof("UpdateContainer: pod=%q container=%q mode=%q", pod.GetName(), ctr.GetName(), mode)
	if mode == "update-reject" && m.getTarget() != "" {
		log.Infof("UpdateContainer: bundling violating update for target %s", m.getTarget())
		return []*api.ContainerUpdate{newUpdate(m.getTarget(), violatingQuota)}, nil
	}
	return nil, nil
}

// StopContainer bundles a violating update into a container stopping
// (UpdateCause_UPDATE_CAUSE_STOP in validation).
func (m *mutator) StopContainer(_ context.Context, pod *api.PodSandbox, ctr *api.Container) ([]*api.ContainerUpdate, error) {
	mode := pod.GetAnnotations()[modeAnnotation]
	log.Infof("StopContainer: pod=%q container=%q mode=%q", pod.GetName(), ctr.GetName(), mode)
	if mode == "stop-reject" && m.getTarget() != "" {
		log.Infof("StopContainer: bundling violating update for target %s", m.getTarget())
		return []*api.ContainerUpdate{newUpdate(m.getTarget(), violatingQuota)}, nil
	}
	return nil, nil
}

// PostStartContainer triggers unsolicited update requests
// (UpdateCause_UPDATE_CAUSE_UNSOLICITED in validation).
func (m *mutator) PostStartContainer(_ context.Context, pod *api.PodSandbox, ctr *api.Container) error {
	mode := pod.GetAnnotations()[modeAnnotation]
	log.Infof("PostStartContainer: pod=%q container=%q mode=%q", pod.GetName(), ctr.GetName(), mode)
	switch mode {
	case "unsolicited-ok":
		go m.unsolicited(m.getTarget(), okQuota, "policy-compliant")
	case "unsolicited-reject":
		go m.unsolicited(m.getTarget(), violatingQuota, "policy-violating")
	case "unknown-ctr":
		go m.unsolicited("this-container-does-not-exist", violatingQuota, "unknown container id")
	}
	return nil
}

// UpdatesRejected logs the notification the adaptation sends when updates
// bundled into a stop or sync are rejected and dropped.
func (m *mutator) UpdatesRejected(_ context.Context, req *api.UpdatesRejectedRequest) error {
	var ids []string
	for _, u := range req.GetRejected() {
		ids = append(ids, u.GetContainerId())
	}
	log.Infof("UpdatesRejected notification: %d updates, cause=%s, containers=[%s], reason=%q",
		len(req.GetRejected()), req.GetCause(), strings.Join(ids, ","), req.GetReason())
	return nil
}

// unsolicited makes an unsolicited UpdateContainers request and logs the
// outcome. A validation rejection comes back as the error of this call.
func (m *mutator) unsolicited(id string, quota int64, why string) {
	time.Sleep(500 * time.Millisecond) // let PostStartContainer return first
	failed, err := m.stub.UpdateContainers([]*api.ContainerUpdate{newUpdate(id, quota)})
	if err != nil {
		log.Errorf("unsolicited update (%s) REJECTED: %v [failed=%d]", why, err, len(failed))
		return
	}
	log.Infof("unsolicited update (%s) APPLIED to %s (quota=%d, failed=%d)", why, id, quota, len(failed))
}

func newUpdate(id string, quota int64) *api.ContainerUpdate {
	u := &api.ContainerUpdate{}
	u.SetContainerId(id)
	u.SetLinuxCPUQuota(quota)
	return u
}

func (m *mutator) recordTargets(ctrs []*api.Container) {
	for _, ctr := range ctrs {
		m.maybeRecordTarget(ctr)
	}
}

func (m *mutator) maybeRecordTarget(ctr *api.Container) {
	if ctr.GetName() != cfg.TargetName {
		return
	}
	m.Lock()
	defer m.Unlock()
	m.targetID = ctr.GetId()
}

func (m *mutator) getTarget() string {
	m.Lock()
	defer m.Unlock()
	return m.targetID
}

func main() {
	m := &mutator{}
	// Note: no stub.WithPluginName/WithPluginIdx here. The stub takes the
	// plugin identity from the NRI_PLUGIN_NAME/NRI_PLUGIN_IDX environment
	// variables set by the runtime for pre-installed plugins, or parses it
	// from the binary name (NN-name) for external plugins. Setting it via
	// options too makes stub.New fail with "plugin ID already set" when
	// launched by the runtime.
	s, err := stub.New(m)
	if err != nil {
		log.Fatalf("failed to create plugin stub: %v", err)
	}
	m.stub = s
	if err := s.Run(context.Background()); err != nil {
		log.Fatalf("plugin exited: %v", err)
	}
}
