# The base of the shell stage must be declared before the first FROM: an ARG
# declared inside a build stage is scoped to that stage and invisible to a
# later FROM (see Dockerfile.prestart). GPUWORKS_L3_SHELL_BASE_IMAGE is the
# same variable the L3 suite and CI already set to point at a mirror.
ARG GPUWORKS_L3_SHELL_BASE_IMAGE=busybox:1.36

# engine: the default image. The engine is a fully static Go binary, so scratch
# keeps the fixture hermetic and avoids a registry dependency during ordinary
# L3 runs. `make fake-engine-image` builds this stage by name, so a builder
# without BuildKit (which builds every stage before the target) never needs
# the shell base image for it.
FROM scratch AS engine
ADD aliases.tar /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/fake-engine"]

# shell: the same engine on busybox, for tests that need a shell inside the
# engine container (writing log markers, opening a terminal). Build it with
# `make fake-engine-shell-image` (tag gpuworks/fake-engine:test-sh); it is
# never the default.
FROM ${GPUWORKS_L3_SHELL_BASE_IMAGE} AS shell
COPY --from=engine /usr/local/bin/ /usr/local/bin/
ENTRYPOINT ["/usr/local/bin/fake-engine"]

# The last stage is what a plain `docker build` without --target produces:
# keep it the scratch engine.
FROM engine
