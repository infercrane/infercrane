#!/usr/bin/env sh
set -eu

tmp_dir=$(mktemp -d "${TMPDIR:-/tmp}/infercrane-markdown-links.XXXXXX")
trap 'rm -rf "$tmp_dir"' EXIT HUP INT TERM

extract_links() {
  awk '
    {
      rest = $0
      while (match(rest, /!?\[[^]]*\]\([^)]*\)/)) {
        token = substr(rest, RSTART, RLENGTH)
        sub(/^.*\]\(/, "", token)
        sub(/\)$/, "", token)
        print token
        rest = substr(rest, RSTART + RLENGTH)
      }

      if (match($0, /^[[:space:]]*\[[^]]+\]:[[:space:]]*[^[:space:]]+/)) {
        token = substr($0, RSTART, RLENGTH)
        sub(/^[^:]+:[[:space:]]*/, "", token)
        print token
      }
    }
  ' "$1"
}

failed=0
for markdown_file in ./*.md sdk/python/README.md sdk/typescript/README.md; do
  [ -f "$markdown_file" ] || continue
  links_file="$tmp_dir/links"
  extract_links "$markdown_file" > "$links_file"

  while IFS= read -r raw_link; do
    link=$raw_link
    case "$link" in
      \<*\>) link=${link#<}; link=${link%>} ;;
      *) link=${link%%[[:space:]]*} ;;
    esac

    case "$link" in
      ''|\#*|http://*|https://*|mailto:*|/*) continue ;;
    esac

    target=${link%%#*}
    [ -n "$target" ] || continue
    source_dir=$(dirname "$markdown_file")
    if [ ! -e "$source_dir/$target" ]; then
      printf '%s: broken relative link: %s\n' "$markdown_file" "$link" >&2
      failed=1
    fi
  done < "$links_file"
done

exit "$failed"
