Read and follow `DEVEL.md` and `AGENTS.md` for repository rules and checks.

- Develop strictly on `devel`; do not create or work on task branches.
- On every commit you make for ATL, use `Alex Chit Hei Wong
  <80015046+alexchwong@users.noreply.github.com>` as both author and committer.
- Retain accurate AI `Co-Authored-By:` trailers, including Claude Code's default
  model-specific trailer. Never include AI session URLs or session trailers in
  commit messages or pull request descriptions.
- Before pushing, inspect the raw author, committer and full message of every
  outgoing commit. Verify the identity above, accurate co-authorship, and absence
  of session URLs or trailers. Also check the description of any PR you prepare.
