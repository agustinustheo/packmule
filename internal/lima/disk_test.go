package lima

import "testing"

func TestParseDiskList(t *testing.T) {
	disks, err := ParseDiskList(nil)
	if err != nil || len(disks) != 0 {
		t.Fatalf("empty output: %v %v", disks, err)
	}
	raw := []byte(`{"name":"ci-1","size":42949672960,"format":"qcow2","dir":"/tmp/_disks/ci-1","instance":"packmule-ci-1","mountPoint":"/mnt/lima-ci-1"}
{"name":"ci-2","size":21474836480,"format":"raw","dir":"/tmp/_disks/ci-2","instance":"","mountPoint":"/mnt/lima-ci-2"}
`)
	disks, err = ParseDiskList(raw)
	if err != nil || len(disks) != 2 {
		t.Fatalf("got %+v, err %v", disks, err)
	}
	if disks[0].Name != "ci-1" || disks[0].Size != 42949672960 || disks[0].Instance != "packmule-ci-1" {
		t.Errorf("first disk = %+v", disks[0])
	}
	if disks[1].Name != "ci-2" || disks[1].Size != 21474836480 || disks[1].Instance != "" {
		t.Errorf("second disk = %+v", disks[1])
	}
	if _, err := ParseDiskList([]byte("not json\n")); err == nil {
		t.Fatal("malformed JSON must fail")
	}
}
