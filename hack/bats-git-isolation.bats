#!/usr/bin/env bats
# Unit tests build throwaway git repositories, and git reads the global
# configuration of whoever runs them: a contributor who signs commits gets a
# signing attempt, and a key prompt, for every fixture commit that does not
# switch signing off itself. The shared helper hides that configuration.

load test_helper

@test "a fixture commit ignores a global configuration that signs commits" {
  tmp=$(mktemp -d)
  mkdir -p "$tmp/home" "$tmp/repo"
  printf '%s\n' '[commit]' '	gpgsign = true' '[gpg]' '	program = false' > "$tmp/home/.gitconfig"
  (
    cd "$tmp/repo"
    export HOME="$tmp/home" XDG_CONFIG_HOME="$tmp/home/.config"
    git init --quiet .
    git -c user.name=Test -c user.email=test@example.invalid commit --quiet --allow-empty --message seed
  )
  rm -rf "$tmp"
}
