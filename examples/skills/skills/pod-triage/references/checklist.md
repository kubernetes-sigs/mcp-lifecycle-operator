# Pod observation checklist

- Read the pod's phase, conditions, container states, and restart counts.
- Inspect scheduling and image-pull events before investigating application logs.
- For a restarting container, inspect the previous container's logs if available.
- Compare readiness failures with the configured probe and application startup time.
- Record the namespace, pod name, container name, and observation time in the summary.

These are read-only observations. They do not require deleting pods, changing
workloads, or executing commands inside containers.
