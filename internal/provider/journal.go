// SPDX-License-Identifier: MIT

package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func (r *layer) pendingFile(in input) string {
	return filepath.Join(r.client.journal, "terraform", r.identity(in)+".json")
}

// flock releases the resource lock when the provider exits.
func (r *layer) lock(in input) (*os.File, error) {
	path := r.pendingFile(in)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("another apply holds this BIG-IP resource")
		}
		return nil, err
	}
	return file, nil
}

func (r *layer) pending(in input) (proposal, error) {
	stored, err := r.locator(in)
	if stored.Completed != "" {
		return proposal{}, err
	}
	return stored, err
}

func (r *layer) locator(in input) (proposal, error) {
	raw, err := os.ReadFile(r.pendingFile(in))
	if errors.Is(err, os.ErrNotExist) {
		return proposal{}, nil
	}
	if err != nil {
		return proposal{}, err
	}
	var stored proposal
	if err := json.Unmarshal(raw, &stored); err != nil {
		return proposal{}, fmt.Errorf("invalid Terraform run locator: %w", err)
	}
	if stored.Request == "" || stored.Input == "" || len(stored.Stored) == 0 {
		return proposal{}, fmt.Errorf("incomplete Terraform run locator")
	}
	return stored, nil
}

func (r *layer) record(in input, approved proposal) error {
	path := r.pendingFile(in)
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := json.NewEncoder(file).Encode(approved); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (r *layer) clear(in input) error {
	err := os.Remove(r.pendingFile(in))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
