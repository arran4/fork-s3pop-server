package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/FractalJim/s3pop-server/backend"
)

// A maildrop is an authorized mailbox. Open is called under the maildrop
// lock and returns a snapshot for one POP3 transaction.
type maildrop interface {
	lockKey() mailboxLocation
	open(context.Context) (maildropSnapshot, error)
}

type maildropSnapshot interface {
	UIDLs() []string
	retrieve(context.Context, int) (io.ReadCloser, error)
	canDelete() bool
	commit(context.Context, []int) error
}

type objectSource interface {
	List(ctx context.Context, prefix string, accept func(string) bool) ([]backend.Object, error)
	Open(context.Context, backend.Object) (io.ReadCloser, error)
}

type deleteObjectFunc func(context.Context, backend.Object) error

type modeFactory struct {
	validate func(backend.Config) error
	build    func(mailboxSpec, backend.Store) maildrop
}

var maildropModes = map[string]modeFactory{
	"direct": {
		validate: func(cfg backend.Config) error {
			if !cfg.CanDeleteConditionally() {
				return errors.New("direct mode requires storage that supports conditional DeleteObject; choose read-only or set conditionalDelete only for a verified compatible endpoint")
			}
			return nil
		},
		build: func(spec mailboxSpec, source backend.Store) maildrop {
			return &objectMaildrop{layout: spec.layout, source: source, erase: source.Delete}
		},
	},
	"read-only": {
		build: func(spec mailboxSpec, source backend.Store) maildrop {
			return &objectMaildrop{layout: spec.layout, source: source}
		},
	},
}

func validateMaildropMode(name string, cfg backend.Config) error {
	mode, exists := maildropModes[name]
	if !exists {
		return fmt.Errorf("unsupported maildrop mode %q", name)
	}
	if mode.validate != nil {
		return mode.validate(cfg)
	}
	return nil
}

func buildMaildrop(spec mailboxSpec, source backend.Store) maildrop {
	return maildropModes[spec.mode].build(spec, source)
}

type objectMaildrop struct {
	layout mailboxLayout
	source objectSource
	erase  deleteObjectFunc
}

func (d *objectMaildrop) lockKey() mailboxLocation { return d.layout.location }

func (d *objectMaildrop) open(ctx context.Context) (maildropSnapshot, error) {
	objects, err := d.source.List(ctx, d.layout.location.Prefix, d.layout.accepts)
	if err != nil {
		return nil, err
	}
	sort.Slice(objects, func(i, j int) bool {
		if objects[i].Modified.Equal(objects[j].Modified) {
			return objects[i].Key < objects[j].Key
		}
		return objects[i].Modified.Before(objects[j].Modified)
	})
	uids := make([]string, len(objects))
	for i, object := range objects {
		uids[i] = objectUIDL(d.layout.location, object)
	}
	return &objectSnapshot{drop: d, objects: objects, uids: uids}, nil
}

// The prefix is a selection attribute. Changing it does not change identity
// for objects that remain visible in a mailbox.
func objectUIDL(location mailboxLocation, object backend.Object) string {
	identity := [6]string{
		location.Namespace, location.Bucket, object.Key, object.ETag,
		fmt.Sprint(object.Size), object.Modified.Format("2006-01-02T15:04:05Z"),
	}
	data, _ := json.Marshal(identity)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

type objectSnapshot struct {
	drop    *objectMaildrop
	objects []backend.Object
	uids    []string
}

func (s *objectSnapshot) UIDLs() []string { return s.uids }

func (s *objectSnapshot) retrieve(ctx context.Context, index int) (io.ReadCloser, error) {
	return s.drop.source.Open(ctx, s.objects[index])
}

func (s *objectSnapshot) canDelete() bool { return s.drop.erase != nil }

func (s *objectSnapshot) commit(ctx context.Context, marked []int) error {
	if len(marked) == 0 {
		return nil
	}
	if !s.canDelete() {
		return errors.New("maildrop is read-only")
	}
	var failures int
	for _, index := range marked {
		if err := s.drop.erase(ctx, s.objects[index]); err != nil {
			failures++
		}
	}
	if failures != 0 {
		return fmt.Errorf("committed %d of %d deletions", len(marked)-failures, len(marked))
	}
	return nil
}
