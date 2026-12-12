// Package resource lists and measures what the tasks of a workspace hold on
// the host (docs/resources.md): their Docker objects, with the CPU and
// memory of their running containers, the shared images they run from, and
// the disk of their worktrees. It changes nothing: it only runs docker
// commands that read (ls, inspect, stats, system df, info) and walks
// worktrees.
//
// The caller passes the tasks and the ledger rows in (Config); the package
// does not open the store. Docker is reached through a sandbox.Runner on
// the host, never through a gate. Each object is attributed to a task of
// the workspace by the sandbox ID in its labels (sandbox.LabelTask,
// sandbox.LabelAgent) or by the ledger, or to the Shared group, or left
// out: another workspace's objects and those atl did not make are never
// shown.
//
// A scan has two parts. Objects lists the objects and samples the running
// containers' CPU and memory, with one docker stats call: cheap, and what
// the TUI repeats. Disk measures volumes, container writable layers
// (docker system df -v) and worktrees (DirSize): it runs only when asked.
package resource

import (
	"context"
	"time"

	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// Kind is the kind of an Object.
type Kind string

// The kinds of objects.
const (
	KindContainer Kind = "container"
	KindNetwork   Kind = "network"
	KindVolume    Kind = "volume"
	KindImage     Kind = "image"
	KindWorktree  Kind = "worktree"
)

// Group is where a task's resources are shown.
type Group string

// The groups. Shared is the images atl runs its own containers from, not
// a task's.
const (
	GroupTask     Group = "task"     // an open task (active, review; backlog with a live session) with objects
	GroupFinished Group = "finished" // a closed task, or a backlog one with no live session, that still has Docker objects
	GroupShared   Group = "shared"
)

// Part is a part of a scan.
type Part string

// The parts.
const (
	PartObjects Part = "objects" // the objects, with the running containers' stats
	PartDisk    Part = "disk"    // volume sizes, container writable layers, worktrees
)

// Rest is the marker of an open task whose resources were given back
// without a status change. It is derived at every scan, never stored.
type Rest string

// The markers.
const (
	RestNone      Rest = ""
	RestSuspended Rest = "suspended" // it has containers, none running, and no live session
	RestFreed     Rest = "freed"     // it has no container, no live session, and has had a session
)

// Task is a task of the workspace, as the caller has it in the database.
type Task struct {
	ID        int64
	Slug      string
	Status    model.Status
	SandboxID string   // sandbox.ID of the task: what its Docker objects are labelled with
	Worktrees []string // the paths of its rw repos' worktrees, present or not
	Live      int      // sessions in a live state in the database
	Ran       bool     // the task has had a session
}

// ImageRow is an image ledger row (the store's ImageUse): task TaskID
// pulled or used an image. ImageID is "" when the gate could not resolve
// it; Ref is normalised, "" for a container made from an ID.
type ImageRow struct {
	TaskID       int64
	ImageID, Ref string
	Kind         string // sandbox.LedgerPulled | sandbox.LedgerUsed
	Seeded       bool
	At           time.Time
}

// VolumeRow is a volume ledger row: a container task TaskID created
// mounted volume Name.
type VolumeRow struct {
	TaskID int64
	Name   string
}

// Stats is the last docker stats sample of a running container.
type Stats struct {
	CPU      float64 // percent of one CPU, as docker stats
	Mem      int64
	MemLimit int64
	PIDs     int
	At       time.Time
}

// Object is a Docker object or a worktree, attributed to a task (TaskID)
// or Shared (TaskID 0). An image several tasks use is one Object under
// each of them, with the same ID.
type Object struct {
	Kind      Kind
	ID        string // full Docker ID ("sha256:..." for an image); a volume's name; a worktree's path
	Name      string // a container's name, a network's, a volume's, an image's first tag (or "<untagged>"), a worktree's directory
	TaskID    int64  // 0: Shared
	Agent     bool   // the task container, which atl made
	Anonymous bool   // volume: unlabelled, the task's through a mount or the ledger
	Built     bool   // image: carries the task's Docker tag
	State     string // container: docker's state (running, exited, ...)
	ImageID   string // container
	Image     string // container: the ref it was made from
	Mounts    []string
	Created   time.Time
	Size      int64 // -1 unknown: never measured (Disk), or not told
	SizeAt    time.Time
	Partial   bool // worktree: some of it could not be read; Size is a lower bound
	Stats     *Stats
	Refs      []string   // image: its tags, in docker's familiar form
	Uses      []ImageRow // image: the ledger rows of the workspace's tasks for it
}

// TaskResources is what one task holds.
type TaskResources struct {
	Task    Task
	Group   Group
	Rest    Rest
	Objects []Object
	Summary Summary
}

// Summary adds up a task's objects. A size is -1 when one of its parts is
// unknown (never measured).
type Summary struct {
	Containers, Running int
	CPU                 float64
	Mem                 int64
	Volumes             int
	VolumeBytes         int64 // -1 never measured
	Images              int
	Disk                int64 // worktrees; -1 never measured
	Freeable            int64 // container writable layers, last on-demand measure; -1 unknown
	SizeAt              time.Time
}

// Inventory is the result of the last scans: the tasks with resources,
// open ones then finished ones, each in the caller's order, and the Shared
// images.
type Inventory struct {
	Tasks   []TaskResources // open, then finished
	Shared  []Object
	Total   Total
	Sandbox bool
	// Docker is docker's error when the last object scan could not reach
	// it, nil when it could. Its objects are then left out; worktrees stay.
	Docker                     error
	ObjectsAt, StatsAt, DiskAt time.Time
}

// Total is the whole workspace: the TOTAL row, `atl res`'s TOTAL line
// and its `total` JSON object. Attribute computes it with the rest.
type Total struct {
	Tasks, Containers, Running int
	CPU                        float64 // sum of the containers' docker stats CPU% (percent of one CPU)
	NCPU                       int     // host CPUs (docker info); CPU/NCPU is the share shown
	Mem                        int64   // sum of the containers' memory
	MemTotal                   int64   // host memory (docker info)
	Disk                       int64   // container writable layers + volumes + images (each image ID once, Shared included) + worktrees
	Partial                    bool    // some size in Disk is unknown (never measured): Disk is a lower bound
}

// Config is what a Scanner reads from. Tasks, Images, Volumes and Reserved
// are called at each object scan; a failure of the ledgers or of Reserved
// leaves them out of that scan and is returned with its result.
type Config struct {
	Run      sandbox.Runner // nil: sandbox.Docker
	Sandbox  bool           // the sandbox is on (Inventory.Sandbox)
	Tasks    func(ctx context.Context) ([]Task, error)
	Images   func(ctx context.Context) ([]ImageRow, error)
	Volumes  func(ctx context.Context) ([]VolumeRow, error)
	Reserved func() ([]string, error)                                    // the workspace's own image names (sandbox.Gate.Reserved)
	Du       func(ctx context.Context, path string) (int64, bool, error) // nil: DirSize
	Now      func() time.Time                                            // nil: time.Now
	Logf     func(format string, args ...any)                            // nil: no log
}
