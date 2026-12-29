# Branchwide

Make the same edits across many branches of a git repository; push it,
and squash it if you want.

It runs a page on your own computer,
and opens it in your default browser.

## What can I do with this?

- Works on a 'specific file across multiple branches' workflow
- Change one line on multiple brances in a repository
- Search and replace any character/string
- Remove specific line
- Previews changes before you commit
- Ability to squash changes into previous commit
- Ability to delete old CI runs, if commit is squashed

## Build and run

Needs Go 1.24 or newer to build, and `git` to run (`ssh` too, for SSH
repositories).

    go build
    ./branchwide

    go test ./...
    GOOS=windows go build        # or darwin, linux

`-port 8080` fixes the port and `-no-browser` prints the address instead of
opening it.

## Download

Each release has a build for Linux, Windows and macOS, for both Intel/AMD
(`amd64`) and ARM (`arm64`; on macOS that means Apple silicon). They aren't
signed, so the first time:

- **macOS:** run `xattr -d com.apple.quarantine branchwide` in the unpacked
  folder.
- **Windows:** if SmartScreen appears, choose **More info**, then **Run anyway**.

### Install

Choose **Install** in the menu, or run `./branchwide -install`. This is for your
user account only, needs no administrator rights, and doesn't download anything.

| | Program | Launcher |
|---|---|---|
| Linux | `~/.local/bin/branchwide` | Applications menu, from `~/.local/share/applications` |
| macOS | `~/Applications/Branchwide.app` | Launchpad and Finder |
| Windows | `%LocalAppData%\Programs\branchwide` | Start menu |

To update, install from the new version. To remove it, run `branchwide
-uninstall`, which on Linux and macOS means the program at the path above. On
Windows it is also under **Settings > Apps**. Your settings are kept.

Starting it again while it is running opens the copy that's already there.

For anyone packaging it, `desktop/` has the desktop entry and the icon as SVG,
PNG, ICO and ICNS. The `.syso` files put the icon into the Windows program; run
`go generate` after changing the ICO.

### Publish

To publish a release, push a tag:

    git tag 1.0.0
    git push origin 1.0.0

## Use

1. Under **Credentials**, set the name and email for commits and add a login
   for the host: a username and access token for HTTPS, or an SSH private key.
2. Paste the repository address and press **Open**.
3. Tick branches, choose a file, click each line to change, and enter its old
   and new text. Lines can come from several files, and **Add
   another** makes a second change on the same line. **Preview** shows the
   result for every branch.
   The **Whole line** button beside it fills in a picked line's original text.
   The file is shown as it is on the highest version among the ticked
   branches (`1.0.0` over `3.4-rc1`), or on the first ticked in the list
   if none is named after a version.
   A picked line can also be set to **Remove the whole line**.

   Or switch to **Search all files** to replace a string, or remove every line
   containing it, throughout each ticked branch. It can be limited to files
   such as `*.gradle, docs/, app/**/*.xml`.
4. **Commit and push** adds the changes to each branch as one commit of their own.
5. Optionally, **Squash into previous commit** folds that commit into the one
   before it, keeping the earlier author, date and message, and force-pushes.
   It can also delete the CI runs of the commit that was folded in: workflow
   runs on GitHub, Gitea and Forgejo, pipelines on GitLab.

## Good to know

- Your git settings, saved logins, `.netrc` and SSH keys are not used. Commits
  are therefore not signed.
- Logins stay in memory unless you tick **Remember**, which stores them
  unencrypted in a file only your user account can read.
- The first connection to an SSH host trusts the key it presents. A different
  key later on is refused.
- It works in its own copy of the repository, in your user cache folder. Your
  working folders are never touched. Deleting that copy is safe, but commits
  pushed earlier can then no longer be squashed from here.
- Every push, forced or not, only goes through if the branch is still where it
  was when loaded.
- With several lines picked, a branch that lacks one of them is left alone.
  Untick **Leave a branch alone unless it has all of these** to change what is
  there instead. Lines that already have the new text, or are already gone when
  you're removing them, don't count as lacking.
- Only commits made with this tool can be squashed, by this tool.
- Editing, pushing and squashing work with any git host. Only deleting CI runs
  depends on what the host runs. That is detected when a login is added, and
  can be chosen by hand next to the login under **Credentials**.
- Deleting CI runs needs an HTTPS login for the host, even if the repository is
  opened over SSH. Only runs of the folded-in commit on the squashed branch go;
  runs of the commit before it, of tags and of other branches stay.

  | Host | The token needs | Notes |
  |---|---|---|
  | GitHub | Actions: Read and write, or `repo` on a classic token | |
  | GitLab | `api` scope, and the Owner role on the project | Merge request pipelines are left alone |
  | Gitea | Write access to repositories | Version 1.25 or newer; cancelling unfinished runs needs 28 |
  | Forgejo | Write access to repositories | Seen in versions 16 and 17; older ones may lack it |

## License

MIT; see [LICENSE](LICENSE). The program also includes the
[Inter](https://rsms.me/inter/) and
[JetBrains Mono](https://www.jetbrains.com/lp/mono/) fonts (SIL Open Font
License 1.1) and [Lucide](https://lucide.dev/icons/) icons (ISC and MIT). Their
licenses are in `web/licenses` and under **Legal** in the menu.
