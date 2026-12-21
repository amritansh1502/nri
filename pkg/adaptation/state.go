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

package adaptation

import (
	"sync"
)

// updateTargets tracks enough runtime state to resolve the target of a
// container update. A ContainerUpdate identifies its target by container ID
// alone. For an update bundled into a request the pod and the container are at
// hand, but an unsolicited update arrives with no other context, and the
// adaptation itself keeps no record of what is running: it relays requests
// between the runtime and the plugins, and asks the runtime for its state
// through SyncFn. Without this a validator could not tell which pod an
// unsolicited update applies to, and every validator would have to track the
// same state itself.
//
// The tracked containers are the ones the runtime reported, so a container
// reflects its state as of the last request it was seen in. That is the
// pristine state with respect to the updates being validated, which have not
// been applied yet.
type updateTargets struct {
	sync.RWMutex
	pods map[string]*PodSandbox
	ctrs map[string]*Container
}

// trackPod records a pod.
func (t *updateTargets) trackPod(pod *PodSandbox) {
	if pod.GetId() == "" {
		return
	}

	t.Lock()
	defer t.Unlock()

	if t.pods == nil {
		t.pods = map[string]*PodSandbox{}
	}
	t.pods[pod.GetId()] = pod
}

// trackContainer records a container.
func (t *updateTargets) trackContainer(ctr *Container) {
	if ctr.GetId() == "" {
		return
	}

	t.Lock()
	defer t.Unlock()

	if t.ctrs == nil {
		t.ctrs = map[string]*Container{}
	}
	t.ctrs[ctr.GetId()] = ctr
}

// forgetPod drops a pod and any container still associated with it. Containers
// of a removed pod are dropped here, because the runtime is not required to
// relay a RemoveContainer for each of them.
func (t *updateTargets) forgetPod(pod *PodSandbox) {
	id := pod.GetId()
	if id == "" {
		return
	}

	t.Lock()
	defer t.Unlock()

	delete(t.pods, id)
	for ctrID, ctr := range t.ctrs {
		if ctr.GetPodSandboxId() == id {
			delete(t.ctrs, ctrID)
		}
	}
}

// forgetContainer drops a container. A container is only dropped once it is
// removed, not when it stops: a stopped container still exists, and updates
// bundled into a StopContainer response must still resolve.
func (t *updateTargets) forgetContainer(ctr *Container) {
	if ctr.GetId() == "" {
		return
	}

	t.Lock()
	defer t.Unlock()

	delete(t.ctrs, ctr.GetId())
}

// trackState records a full state dump of the runtime.
func (t *updateTargets) trackState(pods []*PodSandbox, ctrs []*Container) {
	for _, pod := range pods {
		t.trackPod(pod)
	}
	for _, ctr := range ctrs {
		t.trackContainer(ctr)
	}
}

// resolve returns the containers the updates apply to and the pods of those
// containers, both free of duplicates. An update for a container which is not
// tracked resolves to nothing: the caller decides what to do about it.
func (t *updateTargets) resolve(updates []*ContainerUpdate) ([]*PodSandbox, []*Container) {
	var (
		pods    []*PodSandbox
		ctrs    []*Container
		seenPod = map[string]struct{}{}
		seenCtr = map[string]struct{}{}
	)

	t.RLock()
	defer t.RUnlock()

	for _, u := range updates {
		ctr, ok := t.ctrs[u.GetContainerId()]
		if !ok {
			continue
		}
		if _, ok := seenCtr[ctr.GetId()]; !ok {
			seenCtr[ctr.GetId()] = struct{}{}
			ctrs = append(ctrs, ctr)
		}

		pod, ok := t.pods[ctr.GetPodSandboxId()]
		if !ok {
			continue
		}
		if _, ok := seenPod[pod.GetId()]; !ok {
			seenPod[pod.GetId()] = struct{}{}
			pods = append(pods, pod)
		}
	}

	return pods, ctrs
}
