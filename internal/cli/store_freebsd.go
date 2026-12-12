package cli

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// On UFS with soft updates, the deferred removal of the temporary name
// after rename(2) can advance ctime even after both file and directory
// fsync. Bind persistent ownership to the inode's birth, data and access
// attributes instead. Repair previews still bind ctime for ABA detection.
func installationFileVersion(st unix.Stat_t) string {
	return fmt.Sprintf("%d.%d.%d.%d.%d.%d.%d.%d.%d", st.Btim.Sec, st.Btim.Nsec, st.Mtim.Sec, st.Mtim.Nsec, st.Size, st.Uid, st.Gid, st.Mode, st.Nlink)
}
