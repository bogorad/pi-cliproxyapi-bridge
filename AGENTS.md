# Pi Bridge fork

## After every change

1. Check the Git remotes. Our repository is `bogorad/pi-cliproxyapi-bridge`.
   Upstream is `abix5/pi-cliproxyapi-bridge`. Use the remote that points to
   our fork for all pushes and branch deletions.
2. Keep the integrated fork on `main`. Merge completed work there and
   retain upstream history when integrating upstream changes. Check the
   resulting diff. For Go changes, run `go test ./...`, `go test -race ./...`
   and `go vet ./...`. Resolve failures before publishing.
3. Every tag we create must end in `-fork`. Use annotated tags named
   `v<version>-fork` for every fork build, even when upstream has no
   matching version. For example, tag version `0.13.0` as `v0.13.0-fork`.
   Reserve unsuffixed names for upstream. Never publish an unsuffixed
   alias for our code or move an existing tag to another commit.
   Read `pluginVersion` from `main.go` at the tested commit. Tag that commit
   before removing its branch. Use tags as the version record.
4. When publication is authorized, push `main` and the new tags to our fork.
   Verify the remote commit and each tag target. Keep a separate branch
   for an open upstream PR until that PR is merged or closed.
5. Check local branches, Git worktrees and branches on our GitHub fork.
   Before deleting a branch, verify that its tip is reachable from the
   published fork `main` and that no open PR uses it. Remove clean temporary
   worktrees, then delete the merged local and remote branches. Prune stale
   worktree and remote references. Remove temporary build files.
6. Verify the remaining branches, tags, worktrees and Git status. Report
   any unmerged work, dirty worktrees or active PR branches that remain.
   Preserve unrelated changes. Never force a push or discard unmerged work.
