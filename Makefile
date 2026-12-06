.PHONY: hooks check test build

# Git ignores hooks in a fresh clone, so this runs once per clone.
hooks:
	@git config core.hooksPath .githooks

# What CI runs, in one command. Run it before pushing.
check:
	npx --yes @j178/prek run --all-files
	$(MAKE) test

test:
	go test ./...

# The binary ansible-playbook.yml copies to the server.
build:
	GOOS=linux GOARCH=amd64 go build -o distro-seed-linux .
