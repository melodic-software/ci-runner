package statefs

import (
	"fmt"
	"os"
)

type DurableWrite struct {
	Directory string

	Target string

	TemporaryPattern string

	Mode os.FileMode

	HardenBeforeWrite   func(path string) error
	HardenBeforeReplace func(path string) error
	HardenAfterReplace  func(path string) error

	BeforeReplace func() error

	AfterReplace func() error

	OnCommitFailure func(target string)

	SkipDirectorySync bool

	Labels DurableWriteLabels
}

type DurableWriteLabels struct {
	CreateTemporary string
	SetMode         string
	Write           string
	Flush           string
	Close           string
	Replace         string
	FlushDirectory  string
}

func (plan DurableWrite) WriteBytes(contents []byte) error {
	writer, err := plan.Begin()
	if err != nil {
		return err
	}
	defer writer.Discard()
	if _, err := writer.File().Write(contents); err != nil {
		return labelError(plan.Labels.Write, err)
	}
	return writer.Commit()
}

func (plan DurableWrite) Begin() (*DurableWriter, error) {
	file, err := os.CreateTemp(plan.Directory, plan.TemporaryPattern)
	if err != nil {
		return nil, labelError(plan.Labels.CreateTemporary, err)
	}
	writer := &DurableWriter{plan: plan, file: file, temporaryPath: file.Name()}
	if err := file.Chmod(plan.Mode); err != nil {
		writer.Discard()
		return nil, labelError(plan.Labels.SetMode, err)
	}
	if plan.HardenBeforeWrite != nil {
		if err := plan.HardenBeforeWrite(writer.temporaryPath); err != nil {
			writer.Discard()
			return nil, err
		}
	}
	return writer, nil
}

type DurableWriter struct {
	plan          DurableWrite
	file          *os.File
	temporaryPath string
	committed     bool
}

func (w *DurableWriter) File() *os.File { return w.file }

func (w *DurableWriter) Discard() {
	_ = w.file.Close()
	if !w.committed {
		_ = os.Remove(w.temporaryPath)
	}
}

func (w *DurableWriter) Commit() error {
	if err := w.file.Sync(); err != nil {
		return labelError(w.plan.Labels.Flush, err)
	}
	if err := w.file.Close(); err != nil {
		return labelError(w.plan.Labels.Close, err)
	}
	if w.plan.HardenBeforeReplace != nil {
		if err := w.plan.HardenBeforeReplace(w.temporaryPath); err != nil {
			return err
		}
	}
	if w.plan.BeforeReplace != nil {
		if err := w.plan.BeforeReplace(); err != nil {
			return err
		}
	}
	if err := atomicReplace(w.temporaryPath, w.plan.Target); err != nil {
		return labelError(w.plan.Labels.Replace, err)
	}
	w.committed = true
	if w.plan.AfterReplace != nil {
		if err := w.plan.AfterReplace(); err != nil {
			return w.withdraw(err)
		}
	}
	if w.plan.HardenAfterReplace != nil {
		if err := w.plan.HardenAfterReplace(w.plan.Target); err != nil {
			return w.withdraw(err)
		}
	}
	if w.plan.SkipDirectorySync {
		return nil
	}
	if err := syncDirectory(w.plan.Directory); err != nil {
		return w.withdraw(labelError(w.plan.Labels.FlushDirectory, err))
	}
	return nil
}

func (w *DurableWriter) withdraw(err error) error {
	if w.plan.OnCommitFailure != nil {
		w.plan.OnCommitFailure(w.plan.Target)
	}
	return err
}

func labelError(label string, err error) error {
	if label == "" {
		return err
	}
	return fmt.Errorf("%s: %w", label, err)
}
