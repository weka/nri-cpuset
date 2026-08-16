"""CI/CD flows for weka-nri-cpuset: publishing the plugin image and the
Helm chart pinned to it. Mirrors wekai's .dagger flow (same packaging and
pinning contract) so the release vocabulary is identical across repos.
"""

from .main import NriCpusetFlows as NriCpusetFlows
