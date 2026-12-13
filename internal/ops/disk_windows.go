package ops

import "golang.org/x/sys/windows"

func freeMB(dir string) (uint64, error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(path, &available, nil, nil)
	return available >> 20, err
}

// Windows cannot flush directory handles with File.Sync. Files are synced before rename.
func syncDir(string) error { return nil }
