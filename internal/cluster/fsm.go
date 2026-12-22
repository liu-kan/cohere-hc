package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/hashicorp/raft"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// SQLiteFSM adapts the deterministic local SQLite store into a hashicorp/raft.FSM.
type SQLiteFSM struct {
	Store        *store.Store
	appliedIndex atomic.Uint64
	appliedTerm  atomic.Uint64
}

func NewSQLiteFSM(st *store.Store) *SQLiteFSM {
	return &SQLiteFSM{Store: st}
}

func (f *SQLiteFSM) AppliedIndex() uint64 { return f.appliedIndex.Load() }
func (f *SQLiteFSM) AppliedTerm() uint64  { return f.appliedTerm.Load() }

func (f *SQLiteFSM) Apply(l *raft.Log) any {
	var cmd LogCommand
	if err := json.Unmarshal(l.Data, &cmd); err != nil {
		return ApplyResult{StatusCode: 400, Err: fmt.Errorf("decode raft log: %w", err)}
	}
	res := ApplyToStore(context.Background(), f.Store, cmd, l.Term)
	f.appliedIndex.Store(l.Index)
	f.appliedTerm.Store(l.Term)
	return res
}

func (f *SQLiteFSM) Snapshot() (raft.FSMSnapshot, error) {
	var buf bytes.Buffer
	if err := f.Store.ExportSnapshotTo(context.Background(), &buf); err != nil {
		return nil, err
	}
	return &sqliteSnapshot{data: buf.Bytes()}, nil
}

func (f *SQLiteFSM) Restore(rc io.ReadCloser) error {
	defer rc.Close()
	return f.Store.RestoreSnapshotFrom(context.Background(), rc)
}

type sqliteSnapshot struct {
	data []byte
}

func (s *sqliteSnapshot) Persist(sink raft.SnapshotSink) error {
	if _, err := sink.Write(s.data); err != nil {
		_ = sink.Cancel()
		return err
	}
	return sink.Close()
}

func (s *sqliteSnapshot) Release() {}
