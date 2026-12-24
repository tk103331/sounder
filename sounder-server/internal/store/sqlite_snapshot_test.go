package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteSnapshotRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demo.sqlite")
	db, err := NewSQLiteSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	want := Session{ID: "ses_demo", WorkerID: "demo-worker", Model: "test/model", State: "idle", CreatedAt: time.Now().UTC()}
	if err := db.Create(want); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureDevice(Device{ID: "dev_demo", UserID: "usr_local", WorkerID: "demo-worker", Kind: "desktop-process", WorkerType: "personal-computer"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Save(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewSQLiteSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Get(want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkerID != want.WorkerID || got.Model != want.Model || got.State != want.State {
		t.Fatalf("restored session = %+v, want %+v", got, want)
	}
	device, err := reopened.GetDevice("dev_demo", "usr_local")
	if err != nil {
		t.Fatal(err)
	}
	if device.ConfigMode != "shared" || !device.InheritModels || device.AccessPolicy.Web || device.AccessPolicy.Mobile {
		t.Fatalf("restored device defaults = %+v", device)
	}
}
