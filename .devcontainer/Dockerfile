FROM node:24-trixie-slim

ARG TZ
ENV TZ="$TZ"

ARG CLAUDE_CODE_VERSION=latest
ARG GOVERSION=1.26.3
ARG RUST_VERSION=stable

# Egress for this container is forced through the smokescreen proxy at runtime
# (see docker-compose.yml). At build time the container still has direct
# internet via Docker's default bridge.
RUN apt-get update && apt-get install -y --no-install-recommends \
  less \
  git \
  procps \
  sudo \
  fzf \
  zsh \
  man-db \
  unzip \
  gnupg2 \
  gh \
  iproute2 \
  dnsutils \
  jq \
  nano \
  vim \
  wget \
  curl \
  ca-certificates \
  build-essential \
  pkg-config \
  clang \
  libclang-dev \
  autoconf \
  automake \
  libtool \
  m4 \
  && apt-get clean && rm -rf /var/lib/apt/lists/*

# Install go
RUN rm -rf /usr/local/go
RUN wget "https://golang.org/dl/go${GOVERSION}.linux-arm64.tar.gz" -4
RUN tar -C /usr/local -xvf "go${GOVERSION}.linux-arm64.tar.gz"
RUN rm "go${GOVERSION}.linux-arm64.tar.gz"

# `bindgen` (a transitive dep of rquickjs-sys, which the runtime component
# wraps) discovers libclang via this env var. The aarch64-trixie clang
# package puts the shared lib under /usr/lib/llvm-19/lib.
ENV LIBCLANG_PATH=/usr/lib/llvm-19/lib

# Install rustup with the wasm32-wasip2 target. Toolchain lives system-wide
# under /usr/local/{cargo,rustup}; the dirs are made world-writable after all
# build-time `cargo install`s so the non-root `node` user can install more
# crates at runtime without sudo.
ENV RUSTUP_HOME=/usr/local/rustup \
    CARGO_HOME=/usr/local/cargo \
    PATH=/usr/local/cargo/bin:$PATH
# The Makefile installs its pinned toolchain (RUST_TOOLCHAIN) on first use.
RUN curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs \
    | sh -s -- -y --no-modify-path --profile minimal --default-toolchain ${RUST_VERSION} \
  && rustup target add wasm32-wasip2

# The rest of the build toolchain (wasi-sdk, wasm-tools, wasm-rquickjs,
# esbuild) is pinned in the Makefile, which downloads it into
# ~/.cache/particle/tools on first use (`make tools` does it up front), the
# same way on any machine.

# Open the shared rust dirs to the non-root user, so it can add toolchains,
# targets and crates without sudo.
# `a+rwX` is the right combo: read+write for everyone, plus execute on dirs
# only (capital X) so the registry tree is fully traversable. The tarballs
# we unpack don't always include world-read in their original modes, so just
# `a+w` would leave some `lib.rs` files unreadable to the non-root user.
RUN chmod -R a+rwX /usr/local/rustup /usr/local/cargo

# Ensure default node user has access to /usr/local/share
RUN mkdir -p /usr/local/share/npm-global && \
  chown -R node:node /usr/local/share

ARG USERNAME=node

# Persist bash history.
RUN SNIPPET="export PROMPT_COMMAND='history -a' && export HISTFILE=/commandhistory/.bash_history" \
  && mkdir /commandhistory \
  && touch /commandhistory/.bash_history \
  && chown -R $USERNAME /commandhistory

# Set `DEVCONTAINER` environment variable to help with orientation
ENV DEVCONTAINER=true

# Create workspace and config directories and set permissions
RUN mkdir -p /workspace /home/node/.claude && \
  chown -R node:node /workspace /home/node/.claude

WORKDIR /workspace

ARG GIT_DELTA_VERSION=0.18.2
RUN ARCH=$(dpkg --print-architecture) && \
  wget "https://github.com/dandavison/delta/releases/download/${GIT_DELTA_VERSION}/git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb" && \
  dpkg -i "git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb" && \
  rm "git-delta_${GIT_DELTA_VERSION}_${ARCH}.deb"

# Set up non-root user
USER node

# Install global packages
ENV NPM_CONFIG_PREFIX=/usr/local/share/npm-global
ENV PATH=$PATH:/usr/local/share/npm-global/bin:/usr/local/go/bin

# Set the default shell to zsh rather than sh
ENV SHELL=/bin/zsh

# Set the default editor and visual
ENV EDITOR=nano
ENV VISUAL=nano

# Default powerline10k theme
ARG ZSH_IN_DOCKER_VERSION=1.2.0
RUN sh -c "$(wget -O- https://github.com/deluan/zsh-in-docker/releases/download/v${ZSH_IN_DOCKER_VERSION}/zsh-in-docker.sh)" -- \
  -p git \
  -p fzf \
  -a "source /usr/share/doc/fzf/examples/key-bindings.zsh" \
  -a "source /usr/share/doc/fzf/examples/completion.zsh" \
  -a "export PROMPT_COMMAND='history -a' && export HISTFILE=/commandhistory/.bash_history" \
  -x

# Install Claude
RUN npm install -g @anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}

# tsc, for typechecking the JS components' sources by hand. (The build
# itself uses the Makefile's pinned esbuild.)
RUN npm install -g typescript@^5.6.0

# Install uv (Astral's Python manager) into the user's home and use it to
# install Python + componentize-py. uv is preferred over distro python so
# the version is controlled per-project; componentize-py is the build-time
# tool used by components/python-runtime to bake CPython + the bootstrap
# module into the Python engine.
ENV UV_INSTALL_DIR=/home/node/.local/bin
ENV PATH=/home/node/.local/bin:$PATH
RUN curl -LsSf https://astral.sh/uv/install.sh | sh \
  && uv python install 3.12 \
  && uv tool install componentize-py
