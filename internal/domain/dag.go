package domain

import (
	"errors"
	"fmt"
)

var (
	ErrEmptyPlan           = errors.New("plan must contain at least one task")
	ErrDuplicateTaskID     = errors.New("duplicate task id in plan")
	ErrUnknownDependency   = errors.New("unknown dependency task id")
	ErrDAGCycle            = errors.New("cycle detected in task dependency graph")
	ErrOutputConflict      = errors.New("multiple tasks declare the same logical output URI")
	ErrUnknownInputRef     = errors.New("task references unknown upstream input")
	ErrHostPolicyViolation = errors.New("task allowed_hosts exceeds project whitelist")
	ErrModelPolicyDenied   = errors.New("task model_service is not allowed by project policy")
	ErrEmptyCommand        = errors.New("task command argv must not be empty")
)

// ValidateAndNormalizePlan validates the DAG, input/output contracts, monotonic policy constraints,
// and propagates restricted sensitivity from project and upstream inputs/tasks.
func ValidateAndNormalizePlan(project Project, tasks []Task, deps []TaskDep) ([]Task, error) {
	if len(tasks) == 0 {
		return nil, ErrEmptyPlan
	}

	projectHostSet := toSet(project.AllowedHosts)
	projectModelSet := toSet(project.AllowedModels)

	out := make([]Task, len(tasks))
	copy(out, tasks)

	taskIdx := make(map[string]int, len(out))
	outputsByURI := make(map[string]string)               // canonical URI -> taskID
	outputsByTask := make(map[string]map[string]struct{}) // taskID -> set(URI)

	for i := range out {
		t := &out[i]
		if t.ID == "" {
			return nil, fmt.Errorf("%w: empty task id", ErrDuplicateTaskID)
		}
		if _, exists := taskIdx[t.ID]; exists {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateTaskID, t.ID)
		}
		taskIdx[t.ID] = i

		if len(t.Command) == 0 || t.Command[0] == "" {
			return nil, fmt.Errorf("%w: task %s", ErrEmptyCommand, t.ID)
		}
		if t.WorkdirURI != "" {
			if _, err := ParseLogicalURI(t.WorkdirURI); err != nil {
				return nil, fmt.Errorf("task %s workdir_uri: %w", t.ID, err)
			}
		}

		// Monotonic host whitelist check.
		if len(projectHostSet) > 0 && len(t.AllowedHosts) > 0 {
			for _, h := range t.AllowedHosts {
				if _, ok := projectHostSet[h]; !ok {
					return nil, fmt.Errorf("%w: task %s requests host %q not in project whitelist", ErrHostPolicyViolation, t.ID, h)
				}
			}
		}

		// Monotonic model policy check.
		if t.ModelService != "" && len(projectModelSet) > 0 {
			if _, ok := projectModelSet[t.ModelService]; !ok {
				return nil, fmt.Errorf("%w: task %s requests model %q", ErrModelPolicyDenied, t.ID, t.ModelService)
			}
		}

		// Validate outputs and reject multiple writers to the same logical URI.
		outputsByTask[t.ID] = make(map[string]struct{})
		for j := range t.Outputs {
			u, err := ParseLogicalURI(t.Outputs[j].URI)
			if err != nil {
				return nil, fmt.Errorf("task %s output[%d]: %w", t.ID, j, err)
			}
			canon := u.String()
			t.Outputs[j].URI = canon
			if prevTask, conflict := outputsByURI[canon]; conflict {
				return nil, fmt.Errorf("%w: %s claimed by both %s and %s", ErrOutputConflict, canon, prevTask, t.ID)
			}
			outputsByURI[canon] = t.ID
			outputsByTask[t.ID][canon] = struct{}{}
		}

		if project.Restricted {
			t.Restricted = true
		}
		for j := range t.Inputs {
			u, err := ParseLogicalURI(t.Inputs[j].URI)
			if err != nil {
				return nil, fmt.Errorf("task %s input[%d]: %w", t.ID, j, err)
			}
			t.Inputs[j].URI = u.String()
			if t.Inputs[j].Restricted {
				t.Restricted = true
			}
		}
	}

	// Build adjacency and indegree for Kahn's topological sort.
	adj := make(map[string][]string, len(out))
	indeg := make(map[string]int, len(out))
	depEdges := make(map[string]map[string]struct{}, len(out))
	for _, t := range out {
		indeg[t.ID] = 0
		depEdges[t.ID] = make(map[string]struct{})
	}
	for _, d := range deps {
		if _, ok := taskIdx[d.TaskID]; !ok {
			return nil, fmt.Errorf("%w: task %s", ErrUnknownDependency, d.TaskID)
		}
		if _, ok := taskIdx[d.UpstreamTaskID]; !ok {
			return nil, fmt.Errorf("%w: upstream %s", ErrUnknownDependency, d.UpstreamTaskID)
		}
		if d.TaskID == d.UpstreamTaskID {
			return nil, fmt.Errorf("%w: self-dependency on %s", ErrDAGCycle, d.TaskID)
		}
		if _, dup := depEdges[d.TaskID][d.UpstreamTaskID]; dup {
			continue
		}
		depEdges[d.TaskID][d.UpstreamTaskID] = struct{}{}
		adj[d.UpstreamTaskID] = append(adj[d.UpstreamTaskID], d.TaskID)
		indeg[d.TaskID]++
	}

	// Validate upstream input references.
	for _, t := range out {
		for _, in := range t.Inputs {
			if in.UpstreamTaskID != "" {
				if _, ok := taskIdx[in.UpstreamTaskID]; !ok {
					return nil, fmt.Errorf("%w: task %s references missing upstream task %s", ErrUnknownInputRef, t.ID, in.UpstreamTaskID)
				}
				if _, produced := outputsByTask[in.UpstreamTaskID][in.URI]; !produced {
					return nil, fmt.Errorf("%w: task %s expects %s from %s which does not declare it", ErrUnknownInputRef, t.ID, in.URI, in.UpstreamTaskID)
				}
				if _, linked := depEdges[t.ID][in.UpstreamTaskID]; !linked {
					return nil, fmt.Errorf("%w: task %s consumes output from %s without declaring dependency edge", ErrUnknownInputRef, t.ID, in.UpstreamTaskID)
				}
			}
		}
	}

	// Kahn's topological sort + sensitivity propagation.
	var queue []string
	for _, t := range out {
		if indeg[t.ID] == 0 {
			queue = append(queue, t.ID)
		}
	}
	visited := 0
	for len(queue) > 0 {
		curID := queue[0]
		queue = queue[1:]
		visited++
		curTask := out[taskIdx[curID]]

		for _, nextID := range adj[curID] {
			// Strictest sensitivity rule propagates downstream.
			if curTask.Restricted {
				out[taskIdx[nextID]].Restricted = true
			}
			indeg[nextID]--
			if indeg[nextID] == 0 {
				queue = append(queue, nextID)
			}
		}
	}
	if visited != len(out) {
		return nil, ErrDAGCycle
	}

	return out, nil
}

func toSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	m := make(map[string]struct{}, len(items))
	for _, it := range items {
		m[it] = struct{}{}
	}
	return m
}
