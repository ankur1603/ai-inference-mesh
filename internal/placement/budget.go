// Package placement accounts for the resources offered to staged inference.
package placement

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"ai-inference-mesh/internal/filelock"
	"ai-inference-mesh/internal/hostinfo"
)

const (
	ContextTokens    = 4096
	MaxContextTokens = 32768
	runtimeOverhead  = 256 << 20
)

var ErrCapacity = errors.New("insufficient host memory for stage admission")

type CapacityError struct {
	Required, Available int64
}

func (e *CapacityError) Error() string {
	return fmt.Sprintf("%s: need %d MiB, have %d MiB", ErrCapacity, (e.Required+(1<<20)-1)>>20, e.Available>>20)
}

func (e *CapacityError) Unwrap() error { return ErrCapacity }

// Offer is a worker's usable capacity. Processes on one host share a Host ID.
type Offer struct {
	Prefill *PrefillCost   `json:"prefill_cost,omitempty"`
	Fleet   *FleetCapacity `json:"fleet_spare,omitempty"`
	RuntimeProfile
	RouteFirstPlacement bool   `json:"route_first_placement,omitempty"`
	FullContextCatalog  bool   `json:"full_context_catalog,omitempty"`
	FullContextSessions int    `json:"full_context_sessions,omitempty"`
	HybridText          bool   `json:"hybrid_text_v1,omitempty"`
	QwenMoE             bool   `json:"qwen3_moe_v1,omitempty"`
	Host                string `json:"host"`
	Memory              int64  `json:"memory"`
	Weights             int64  `json:"weights"`
	Disk                int64  `json:"disk"`
	Local               bool   `json:"-"`
}

// WorkerOffer describes the limits selected on a device.
type WorkerOffer struct {
	Runtime    string `json:"runtime,omitempty"`
	WeightsMiB int64  `json:"weights_mib"`
	DiskMiB    int64  `json:"disk_mib"`
	CPUThreads int    `json:"cpu_threads"`
	Managed    bool   `json:"managed,omitempty"`
	Paused     bool   `json:"paused,omitempty"`
	Draining   bool   `json:"draining,omitempty"`
}

func (o WorkerOffer) Valid() bool {
	return len(o.Runtime) <= 32 && o.WeightsMiB >= 0 && o.WeightsMiB <= 1<<20 &&
		o.DiskMiB > 0 && o.DiskMiB <= 1<<20 && o.CPUThreads > 0 && o.CPUThreads <= 1<<16
}

func (o Offer) Valid() bool {
	id, err := hex.DecodeString(o.Host)
	fleetValid := o.Fleet == nil || (o.Fleet.valid() && o.Fleet.MemoryBytes <= o.Memory && o.Fleet.CacheBytes <= o.Disk)
	return fleetValid && o.validProfile() && err == nil && len(id) == 16 && o.Memory > 0 && o.Memory <= 1<<50 &&
		o.Weights > 0 && o.Weights <= 1<<50 && o.Disk > 0 && o.Disk <= 1<<50
}

// Memory estimates resident weights and conversion memory plus KV and scratch.
// Callers include the contexts they admit and cap their length at ContextTokens.
func Memory(weights, kv, temporary int64) int64 {
	return weights + kv + temporary + weights/8 + runtimeOverhead
}

type Host struct {
	dir   string
	limit int64
}

func OpenHost() (*Host, error) {
	total := hostinfo.PhysicalMemory()
	if total == 0 {
		return nil, errors.New("cannot detect physical memory for stage admission")
	}
	root, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, "mlx-mesh", "host-reservations")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Host{dir: dir, limit: int64(total / 2)}, nil
}

func (h *Host) locked(ctx context.Context) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(h.dir, "host.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := filelock.Acquire(ctx, lock); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

type reservation struct {
	Memory int64
	Disk   int64
}

func (h *Host) available() (reservation, error) {
	paths, err := filepath.Glob(filepath.Join(h.dir, "reservation-*"))
	if err != nil {
		return reservation{}, err
	}
	left := reservation{Memory: h.limit}
	for _, path := range paths {
		file, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			return reservation{}, err
		}
		acquired, err := filelock.TryAcquire(file)
		if err != nil {
			file.Close()
			return reservation{}, err
		}
		if acquired {
			file.Close()
			if err := os.Remove(path); err != nil {
				return reservation{}, err
			}
			continue
		}
		var reserved reservation
		err = json.NewDecoder(file).Decode(&reserved)
		file.Close()
		if err != nil || reserved.Memory <= 0 || reserved.Memory > h.limit || reserved.Disk < 0 {
			return reservation{}, errors.New("invalid live host reservation")
		}
		left.Memory -= reserved.Memory
		left.Disk += reserved.Disk
	}
	if free := hostinfo.AvailableMemory(); free != 0 {
		left.Memory = min(left.Memory, max(0, int64(free)-int64(runtimeOverhead)))
	}
	left.Memory = max(0, left.Memory)
	return left, nil
}

func (h *Host) Offer(ctx context.Context, cluster, cache string, weights, disk int64) (Offer, error) {
	lock, err := h.locked(ctx)
	if err != nil {
		return Offer{}, err
	}
	defer lock.Close()
	left, err := h.available()
	if err != nil {
		return Offer{}, err
	}
	path := filepath.Join(h.dir, "identity")
	identity, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		identity = []byte(rand.Text())
		if err := os.WriteFile(path, identity, 0600); err != nil {
			return Offer{}, err
		}
	} else if err != nil {
		return Offer{}, err
	}
	id := sha256.Sum256(append(append(identity, 0), cluster...))
	free, err := hostinfo.FreeDisk(cache)
	if err != nil {
		return Offer{}, err
	}
	return Offer{Host: hex.EncodeToString(id[:16]), Memory: left.Memory, Weights: weights,
		Disk: min(disk, max(0, free-left.Disk-(512<<20)))}, nil
}

// Reserve holds a process-scoped lease until the caller closes it. If a worker
// exits, the OS releases its lock and the next admission reclaims its record.
func (h *Host) Reserve(ctx context.Context, bytes int64) (*os.File, error) {
	return h.ReserveInstall(ctx, bytes, 0, "")
}

func (h *Host) ReserveInstall(ctx context.Context, bytes, disk int64, cache string) (*os.File, error) {
	lock, err := h.locked(ctx)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	left, err := h.available()
	if err != nil {
		return nil, err
	}
	if bytes <= 0 || bytes > left.Memory {
		return nil, &CapacityError{Required: bytes, Available: left.Memory}
	}
	if disk > 0 {
		free, err := hostinfo.FreeDisk(cache)
		if err != nil {
			return nil, err
		}
		if disk > free-left.Disk-(512<<20) {
			return nil, errors.New("insufficient free disk for stage installation")
		}
	}
	file, err := os.CreateTemp(h.dir, "reservation-")
	if err != nil {
		return nil, err
	}
	if err := filelock.Acquire(ctx, file); err != nil {
		file.Close()
		os.Remove(file.Name())
		return nil, err
	}
	if err := json.NewEncoder(file).Encode(reservation{Memory: bytes, Disk: disk}); err != nil {
		file.Close()
		os.Remove(file.Name())
		return nil, err
	}
	return file, nil
}
