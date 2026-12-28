package runtime

// fakeUploadFilesUploadArm is a shell fragment for a fake openshell's
// "sandbox upload" handler: it copies a sandbox.UploadFiles archive to its
// exact remote path on the host, so fakeUploadFilesExecArm can extract it.
const fakeUploadFilesUploadArm = `case "$6" in /tmp/fs-upload-*.tar) cp -- "$5" "$6"; exit $? ;; esac`

// fakeUploadFilesExecArm returns a case arm for a fake openshell's
// "sandbox exec" handler that runs a sandbox.UploadFiles extraction on the
// host: the archive is unpacked into its staging directory for real, and
// each file's final mv stores it in storeDir under its remote path with "/"
// replaced by "_", the same layout the fakes use for single-file uploads.
// The mkdir -p of sandbox parent directories is skipped. It must come
// before any arm matching "mkdir -m 700 -- '/tmp/...".
func fakeUploadFilesExecArm(storeDir string) string {
	return `"mkdir -m 700 -- '/tmp/fs-upload-"*"tar -xf"*)
      sh -c 'mkdir() { if [ "$1" = -p ]; then return 0; fi; command mkdir "$@"; }; mv() { shift; shift; cp -p -- "$1" '\''` + storeDir + `/'\''"$(printf "%s" "$2" | tr / _)"; }; '"$last"
      exit $? ;;`
}
