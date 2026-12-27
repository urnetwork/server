//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The disk under a Community laptop's store, which a case can hold up as if it had stopped answering. What the laptop
// still answers then, it answers without reading its store.

package sidecare2e

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
)

// The disk a Community laptop keeps its network's store on, which a case can hold up: while it is held, nothing of the
// store is read or written and every call waits, as on a disk that has stopped answering. So whatever the laptop still
// answers, it answers from memory. Safe for concurrent use.
type bwStoreDisk struct {
	sidecar.StorageFs
	// what the disk holds the store under, which the case's close looks through
	folder string

	stateLock sync.Mutex
	// closed when the disk answers again, nil while it does
	held chan struct{}
}

// A disk under the test's own directory, there for as long as the test is.
func newBwStoreDisk(t testing.TB) *bwStoreDisk {
	t.Helper()
	folder := t.TempDir()
	storageFs, err := sidecar.NewStorageOsFs(filepath.Join(folder, "store"))
	if err != nil {
		t.Fatal(err)
	}
	return &bwStoreDisk{StorageFs: storageFs, folder: folder}
}

// Holds the disk up until the answer is called.
func (self *bwStoreDisk) hold() func() {
	held := make(chan struct{})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.held = held
	return sync.OnceFunc(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.held = nil
		close(held)
	})
}

// Returns once the disk answers.
func (self *bwStoreDisk) await() {
	held := func() chan struct{} {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.held
	}()
	if held != nil {
		<-held
	}
}

// See sidecar.StorageFs.
func (self *bwStoreDisk) OpenStorageRoot(directory string) (sidecar.StorageRoot, error) {
	self.await()
	root, err := self.StorageFs.OpenStorageRoot(directory)
	if err != nil {
		return nil, err
	}
	return &bwStoreRoot{StorageRoot: root, disk: self}, nil
}

// One store's directory on the disk.
type bwStoreRoot struct {
	sidecar.StorageRoot
	disk *bwStoreDisk
}

// See sidecar.StorageRoot.
func (self *bwStoreRoot) Lstat(name string) (sidecar.StorageFileInfo, error) {
	self.disk.await()
	return self.StorageRoot.Lstat(name)
}

// See sidecar.StorageRoot.
func (self *bwStoreRoot) OpenFile(name string) (sidecar.StorageFile, error) {
	self.disk.await()
	return self.file(self.StorageRoot.OpenFile(name))
}

// See sidecar.StorageRoot.
func (self *bwStoreRoot) CreateFile(name string) (sidecar.StorageFile, error) {
	self.disk.await()
	return self.file(self.StorageRoot.CreateFile(name))
}

// See sidecar.StorageRoot.
func (self *bwStoreRoot) Rename(oldName string, newName string) error {
	self.disk.await()
	return self.StorageRoot.Rename(oldName, newName)
}

// See sidecar.StorageRoot.
func (self *bwStoreRoot) OpenDirectory(name string) (sidecar.StorageDirectory, error) {
	self.disk.await()
	return self.StorageRoot.OpenDirectory(name)
}

// A file opened on the disk waits as the disk does.
func (self *bwStoreRoot) file(file sidecar.StorageFile, err error) (sidecar.StorageFile, error) {
	if err != nil {
		return nil, err
	}
	return &bwStoreFile{StorageFile: file, disk: self.disk}, nil
}

// One open file on the disk.
type bwStoreFile struct {
	sidecar.StorageFile
	disk *bwStoreDisk
}

// See io.ReaderAt.
func (self *bwStoreFile) ReadAt(content []byte, offset int64) (int, error) {
	self.disk.await()
	return self.StorageFile.ReadAt(content, offset)
}

// See io.WriterAt.
func (self *bwStoreFile) WriteAt(content []byte, offset int64) (int, error) {
	self.disk.await()
	return self.StorageFile.WriteAt(content, offset)
}
