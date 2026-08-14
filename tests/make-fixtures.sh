#!/bin/sh
# Build the malicious archives the rejection suite fires at the dashboard.
# Runs INSIDE the container, so it needs nothing on the host and produces the
# same bytes everywhere.
#
# Usage: make-fixtures.sh <output-dir>
#
# Most of these cannot be produced with tar itself: tar strips leading "/" and
# refuses to store "../" members, which is precisely the attack we need to
# represent. So the headers are written by hand. A ustar header is 512 bytes of
# mostly-ASCII with NUL padding; "~" stands in for NUL while the checksum is
# computed, then tr swaps them for real NULs at the end.
set -eu

OUT="${1:?usage: make-fixtures.sh <output-dir>}"
mkdir -p "$OUT"

# emit_tar <name> <typeflag> <linkname> <content>
#   typeflag: 0 file, 1 hardlink, 2 symlink, 6 fifo
emit_tar() {
  awk -v NAME="$1" -v TYPE="$2" -v LINK="$3" -v DATA="$4" '
    function pad(s, n,   r) { r = s; while (length(r) < n) r = r "~"; return substr(r, 1, n) }
    function ordc(c) { return (c == "~") ? 0 : ORD[c] }
    BEGIN {
      for (i = 32; i < 127; i++) ORD[sprintf("%c", i)] = i
      size = (TYPE == "0") ? length(DATA) : 0
      h = pad(NAME, 100) \
          pad(sprintf("%07o", 420), 8) \
          pad(sprintf("%07o", 0), 8) \
          pad(sprintf("%07o", 0), 8) \
          pad(sprintf("%011o", size), 12) \
          pad(sprintf("%011o", 1700000000), 12) \
          "        " \
          TYPE \
          pad(LINK, 100) \
          "ustar~" "00" \
          pad("root", 32) pad("root", 32) \
          pad("", 8) pad("", 8) pad("", 155)
      h = pad(h, 512)
      sum = 0
      for (i = 1; i <= 512; i++) sum += ordc(substr(h, i, 1))
      # The checksum field is written as 6 octal digits, a NUL, then a space.
      out = substr(h, 1, 148) sprintf("%06o", sum) "~ " substr(h, 157)
      printf "%s", out
      if (size > 0) {
        printf "%s", DATA
        for (i = size; i % 512 != 0; i++) printf "~"
      }
      for (i = 0; i < 1024; i++) printf "~"   # two zero blocks end the archive
    }' | tr '~' '\000'
}

crafted() {  # crafted <fixture-name> <member> <type> <link>
  emit_tar "$2" "$3" "${4:-}" "hello" | gzip > "$OUT/$1"
}

crafted absolute.tar.gz     "/etc/passwd"          0
crafted dotdot.tar.gz       "../../etc/passwd"     0
crafted nested-dotdot.tar.gz "alice/../../etc/passwd" 0
crafted symlink.tar.gz      "evil"                 2 "../../etc/passwd"
crafted hardlink.tar.gz     "evil"                 1 "../../etc/passwd"
crafted fifo.tar.gz         "pipe"                 6

# Not-really-gzip cases.
work=$(mktemp -d)
mkdir -p "$work/alice"
echo "collection" > "$work/alice/collection.anki2"

tar -cf "$OUT/uncompressed.tar.gz" -C "$work" alice          # tar, not gzipped
head -c 512 /dev/urandom > "$OUT/random.tar.gz"              # not an archive
echo "this is not a tar" | gzip > "$OUT/gzip-not-tar.tar.gz" # gzip of plain text

# The control: a real archive in the shape backup.sh produces. If this is
# rejected the validator is too strict, which a rejection-only suite would miss.
tar -czf "$OUT/valid.tar.gz" -C "$work" .

rm -rf "$work"
ls -1 "$OUT"
