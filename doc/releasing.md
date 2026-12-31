# Making a Perkeep release

Releases are git tags of the form `vX.Y` on a commit on master, named
after a city. Pushing the tag is what builds and publishes the release;
there is no release branch, and the `VERSION` file stays `master`.

1.  Write the release notes in `doc/release/X.Y.md`, following the
    previous release's: a `# Perkeep X.Y ("City")` title, the release
    date, an introduction with the highlights, the changes since the
    last release grouped by area and credited to their authors, and
    the new contributors. The website serves the file as
    `/doc/release/X.Y`.

    The changes are in `git log vPREV..master`, and the merged pull
    requests with their authors in:

        $ gh pr list --repo perkeep/perkeep --state merged --limit 1000 \
            --search "merged:>YYYY-MM-DD"

2.  In [website/content/download.md](/download), update the latest
    release, its date, and the link to its binaries, and add the
    release to the top of the release notes list. Update the latest
    release on the [home page](/) too, in `website/content/index.html`.

3.  Merge the notes to master, and check that its CI passes.

4.  Tag that commit and push the tag:

        $ git tag -a vX.Y -m "Perkeep X.Y" <commit>
        $ git push origin vX.Y

    This runs two workflows:

    *   [release.yml](https://github.com/perkeep/perkeep/blob/master/.github/workflows/release.yml)
        builds the Linux and Windows binaries and creates the
        [GitHub release](https://github.com/perkeep/perkeep/releases)
        with them. macOS binaries aren't built, as they would need to
        be signed and notarized.
    *   [docker.yml](https://github.com/perkeep/perkeep/blob/master/.github/workflows/docker.yml)
        publishes the `ghcr.io/perkeep/perkeep:vX.Y` and
        `ghcr.io/perkeep/perkeep:base-vX.Y`
        [container images](https://github.com/perkeep/perkeep/pkgs/container/perkeep).

5.  Once release.yml has created the release, use the notes as its
    description:

        $ gh release edit vX.Y --repo perkeep/perkeep --notes-file doc/release/X.Y.md

6.  Deploy the website, which isn't deployed automatically, from the
    root of a checkout of the tag:

        $ fly deploy

7.  Announce the release on the
    [mailing list](https://groups.google.com/group/camlistore).
