---
name: diagnose-pods
description: Investigate an unhealthy Kubernetes pod using read-only observations.
---
# Diagnose an unhealthy pod

Use this skill when a pod is pending, restarting, or failing readiness checks.

1. Ask for the pod's namespace and name.
2. Read [the observation checklist](references/checklist.md).
3. Gather pod status, events, and relevant container logs with the client's tools.
4. Explain the observed failure and suggest the smallest next diagnostic step.

Keep observations separate from hypotheses. Ask before making changes to the cluster.
