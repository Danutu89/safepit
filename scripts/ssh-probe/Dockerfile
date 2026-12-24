# The node of the ssh probe (see probe.sh): the node of agent-probe, with runsc,
# and an SSH client: it is the user's machine too.
ARG NODE_IMAGE=sp-ssh-node
FROM ${NODE_IMAGE}
RUN apt-get update && apt-get install -y --no-install-recommends openssh-client \
 && rm -rf /var/lib/apt/lists/*
