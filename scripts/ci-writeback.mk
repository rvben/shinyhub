# Manual experiment on disposable runners. Never change a developer machine
# or a shared worker when invoking the benchmark locally.
.PHONY: prepare restored counters

prepare:
	@test "$$GITHUB_ACTIONS" = true && test "$$GITHUB_EVENT_NAME" = workflow_dispatch && test "$$RUNNER_TYPE" = github-hosted && test "$$(uname -s)" = Linux
	@printf '%s\n' "$$CACHE_SUFFIX" | grep -Eq '^[0-9]+-[0-9]+$$'
	@go env -json GOMODCACHE GOCACHE
	@echo "gomodcache=$$(go env GOMODCACHE)" >> "$$GITHUB_OUTPUT"
	@echo "gocache=$$(go env GOCACHE)" >> "$$GITHUB_OUTPUT"
	@lscpu | grep -E 'Architecture:|Model name:|^CPU\(s\):'
	@sysctl vm.dirty_background_ratio vm.dirty_ratio vm.dirty_expire_centisecs vm.dirty_writeback_centisecs
	@case "$$MODE" in \
		default) ;; \
		delayed) sudo sysctl -w vm.dirty_background_ratio=50 vm.dirty_ratio=80 \
			vm.dirty_expire_centisecs=60000 vm.dirty_writeback_centisecs=60000 ;; \
		*) exit 2 ;; \
	esac
	@$(MAKE) -f scripts/ci-writeback.mk counters

restored: counters
	@test "$$EXACT_HIT" = true || { echo "Expected an exact cache hit" >&2; exit 1; }

counters:
	@grep -E '^(MemAvailable|Dirty|Writeback):' /proc/meminfo
	@grep '^pgpgout ' /proc/vmstat
	@cat /proc/pressure/memory
