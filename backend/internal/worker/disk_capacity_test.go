package worker

import "testing"

func TestCalculateDiskCapacityUsesFilesystemAndReserve(t *testing.T) {
	got := calculateDiskCapacityGB(2048, 1900, 0, 0, 100, 1)
	if got != 1800 {
		t.Fatalf("capacity=%d want=1800", got)
	}
}

func TestCalculateDiskCapacityDoesNotDoubleCountReservations(t *testing.T) {
	got := calculateDiskCapacityGB(2048, 1780, 120, 0, 100, 1)
	if got != 1800 {
		t.Fatalf("capacity=%d want=1800", got)
	}
}

func TestCalculateDiskCapacityHonorsOptionalCap(t *testing.T) {
	got := calculateDiskCapacityGB(2048, 1900, 0, 1500, 100, 1)
	if got != 1500 {
		t.Fatalf("capacity=%d want=1500", got)
	}
}

func TestCalculateDiskCapacityUsesAutomaticReserve(t *testing.T) {
	got := calculateDiskCapacityGB(2000, 2000, 0, 0, 0, 1)
	if got != 1900 {
		t.Fatalf("capacity=%d want=1900", got)
	}
}

func TestCalculateDiskCapacityOvercommitStillNeedsRealFreeSpace(t *testing.T) {
	// 244 GB usable at 8x: bookings may add up to 1952 GB while the disk is empty.
	if got := calculateDiskCapacityGB(256, 176, 900, 0, 12, 8); got != 1064 {
		t.Fatalf("capacity=%d want=1064 (176 free + 900 booked - 12 reserve)", got)
	}
	if got := calculateDiskCapacityGB(256, 256, 1900, 0, 12, 8); got != 1952 {
		t.Fatalf("capacity=%d want=1952 (244 * 8)", got)
	}
	// Disk really filled to the reserve: nothing more is admitted, whatever the ratio.
	if got := calculateDiskCapacityGB(256, 12, 900, 0, 12, 8); got != 900 {
		t.Fatalf("capacity=%d want=900 (no room past what is booked)", got)
	}
}
