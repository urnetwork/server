#!/bin/sh
# Makes, of a Linux distribution's git package, the folder that UR_E2E_OLDER_GIT names to the suite's cases: a stock git
# older than the worker's own, for the laptop of a case whose devices have different ones. DESIGN.md 22.9 starts at 2.34,
# which is Ubuntu 22.04's.
#
#   container/older-git.sh GIT_DEB OUTPUT [IMAGE]
#
# OUTPUT is a new folder: bin/git, and beside it the names that git's own programs are called by, runs the package's git
# with the package's commands (git-core) and templates, wherever the folder lies. The package is unpacked in a container
# of the worker's image with no network, and its git has to run there, on the image's libraries. Nothing is installed.
set -eu
umask 022

if [ $# -lt 2 ] || [ $# -gt 3 ]; then
    echo "usage: older-git.sh GIT_DEB OUTPUT [IMAGE]" >&2
    exit 64
fi
package=$1 output=$2 image=${3:-sidecar-test-e2e-worker:2}
if [ ! -f "$package" ]; then
    echo "older-git: there is no package at $package" >&2
    exit 66
fi
# a folder with an earlier version's commands in it would mix the two
if ! mkdir "$output"; then
    echo "older-git: $output has to be a new folder" >&2
    exit 73
fi

# What runs in the container: the package on its standard input, the folder as a tar on its standard output.
unpack='
set -eu
cat > /tmp/git.deb
built=$(dpkg-deb --field /tmp/git.deb Architecture) here=$(dpkg --print-architecture)
if [ "$built" != "$here" ]; then
    echo "older-git: the package is for $built and the worker is $here" >&2
    exit 65
fi
dpkg-deb --extract /tmp/git.deb /tmp/package
mkdir -p /tmp/folder/bin
mv /tmp/package/usr/lib/git-core /tmp/folder/git-core
mv /tmp/package/usr/share/git-core/templates /tmp/folder/templates
cat > /tmp/folder/bin/git <<"END"
#!/bin/sh
# git looks for its commands and templates under /usr, where the worker has those of its own git.
root=$(cd "${0%/*}/.." && pwd)
export GIT_EXEC_PATH="$root/git-core" GIT_TEMPLATE_DIR="$root/templates"
exec "$root/git-core/${0##*/}" "$@"
END
chmod 755 /tmp/folder/bin/git
for name in git-receive-pack git-upload-archive git-upload-pack; do
    ln -s git "/tmp/folder/bin/$name"
done
for program in /tmp/folder/git-core/*; do
    if ldd "$program" 2>/dev/null | grep "not found" >&2; then
        echo "older-git: the worker lacks a library of ${program##*/}" >&2
        exit 69
    fi
done
echo "older-git: $(env -i /tmp/folder/bin/git --version), the worker has $(git --version)" >&2
tar -C /tmp/folder -cf - .
'
kept=$output/folder.tar
if ! docker run --rm --pull=never --network none -i --entrypoint /bin/sh "$image" -c "$unpack" < "$package" > "$kept"; then
    rm -r "$output"
    exit 69
fi
tar -xf "$kept" -C "$output"
rm "$kept"
