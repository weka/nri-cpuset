from typing import Annotated

import dagger
from dagger import Ignore, dag, function, object_type

LINUX_AMD64 = dagger.Platform("linux/amd64")

# Image releases are multi-arch: one manifest list covering both platforms, so
# a DaemonSet resolves the right variant per node (amd64 servers, arm64/Grace).
IMAGE_PLATFORMS = [
    dagger.Platform("linux/amd64"),
    dagger.Platform("linux/arm64"),
]

# Mirrors this repo's .gitignore so a publish digest isn't polluted by local
# build artifacts, IDE state, generated vendor/, or the dagger module's own
# generated sdk/.
SOURCE_IGNORE = [
    "*/.git",
    "*/.DS_Store",
    ".dagger",
    "!.dagger/src/",
    ".idea",
    ".temp",
    "/bin",
    "/dist",
    "/vendor",
    "*.log",
    "*.out",
    "coverage.out",
    "test/e2e/.test-reports",
    "test/e2e/test",
]

CHART_DIR = "deploy/helm/weka-nri-cpuset"
CHART_NAME = "weka-nri-cpuset"


async def _calc_version(src: dagger.Directory) -> str:
    """Content-hash fallback version, same scheme as wekai's flows."""
    digest = await src.digest()
    sha = digest.split(":")[-1]
    return f"v999.0.0-{sha[:12]}"


async def _publish_image(
    source: dagger.Directory,
    registry: str,
    version: str = "",
) -> tuple[str, str]:
    """Builds and publishes the plugin image from this repo's own Dockerfile.

    Shared by `publish` and `push_helm` so there is exactly one
    build/tag/publish code path — `push_helm` awaits this to completion before
    touching the chart, which is what makes "image pushed before chart push"
    hold by construction rather than by convention.

    Returns (image_name, version).

    version: explicit version stamp (e.g. a semver tag from CI); when empty,
    falls back to the content-hash scheme (_calc_version's v999.0.0-<sha12>).
    """
    if not version:
        version = await _calc_version(source)
    variants = [source.docker_build(platform=p) for p in IMAGE_PLATFORMS]
    image_name = f"{registry}:{version}"
    # publish() with platform_variants pushes a manifest list; the first
    # container is one variant, the rest ride along
    await variants[0].publish(image_name, platform_variants=variants[1:])
    return image_name, version


def _package_chart(
    chart: dagger.Directory,
    registry: str,
    version: str,
) -> dagger.Container:
    """Packages the chart pinned to one image, WITHOUT pushing.

    Split from pushing so a local build can exercise the identical packaging —
    the stamping below IS the pinning contract, and a local path that
    reimplemented it with its own `helm package` would drift from the released
    artifact precisely where it matters.

    Version pinning is pure propagation: only Chart.yaml is stamped, and the
    daemonset template resolves the tag via `imageTag | default
    .Chart.AppVersion`, so values.yaml never carries a hardcoded version.
    imageRepository IS synced to the real destination, so publishing to a
    custom registry cannot yield a chart pointing at the default one.
    """
    return (
        dag.container(platform=LINUX_AMD64)
        .from_("alpine:latest")
        .with_exec(["apk", "add", "--no-cache", "helm"])
        .with_directory("/chart", chart)
        .with_exec(["sed", "-i", f"s/^version:.*/version: {version}/", "/chart/Chart.yaml"])
        .with_exec(["sed", "-i", f's/^appVersion:.*/appVersion: "{version}"/', "/chart/Chart.yaml"])
        .with_exec(["sed", "-i", f"s|^imageRepository:.*|imageRepository: {registry}|", "/chart/values.yaml"])
        .with_exec(["helm", "package", "/chart", "--destination", "/out"])
    )


async def _package_and_push_chart(
    chart: dagger.Directory,
    chart_name: str,
    registry: str,
    version: str,
    helm_registry: str,
    helm_username: dagger.Secret,
    helm_password: dagger.Secret,
) -> str:
    """Packages the chart and pushes it. See _package_chart for the pinning."""
    registry_host = helm_registry.split("/")[0]
    packaged = _package_chart(chart, registry, version)
    await (
        packaged
        .with_secret_variable("HELM_USER", helm_username)
        .with_secret_variable("HELM_PASS", helm_password)
        .with_exec(["sh", "-c",
                    f"echo $HELM_PASS | helm registry login {registry_host} -u $HELM_USER --password-stdin && "
                    f"helm push /out/{chart_name}-*.tgz oci://{helm_registry}"])
    ).stdout()
    return f"oci://{helm_registry}/{chart_name}:{version}"


@object_type
class NriCpusetFlows:
    @function
    async def publish(
        self,
        source: Annotated[dagger.Directory, Ignore(SOURCE_IGNORE)],
        registry: str = "quay.io/weka.io/weka-nri-cpuset",
        version: str = "",
    ) -> str:
        """Builds and publishes the plugin image from this repo's Dockerfile.

        The Dockerfile is the single source of truth for the build; this
        function does not reimplement its steps. Tagged v999.0.0-<sha12> of
        the source digest unless an explicit version is given.

        Args:
            registry: Target image registry:repo (tag is appended).
            version: Explicit version stamp (e.g. a semver tag from the
                release workflow). Empty = content-hash scheme.
        """
        image_name, _version = await _publish_image(source, registry, version)
        return f"Published weka-nri-cpuset image: {image_name}"

    @function
    async def build(
        self,
        source: Annotated[dagger.Directory, Ignore(SOURCE_IGNORE)],
        registry: str = "quay.io/weka.io/weka-nri-cpuset",
        version: str = "",
    ) -> dagger.Directory:
        """Builds the image and packages the chart WITHOUT pushing, returning
        a directory holding the packaged .tgz.

        The point is that it runs the same code as a release. Testing a chart
        by hand means reimplementing the version stamping and imageRepository
        sync that _package_chart does, and a local check that reimplements the
        pinning contract will agree with the released artifact right up until
        it matters. Needs no registry credentials.

            dagger call build --source=. export --path=./dist

        Args:
            registry: Image repo the chart is pinned to, as a release would.
            version: Explicit stamp; empty = content-hash scheme.
        """
        if not version:
            version = await _calc_version(source)
        # Built, not published: proves the Dockerfile still builds FOR EVERY
        # RELEASE PLATFORM, which is the other half of what a pre-merge check
        # is for.
        for platform in IMAGE_PLATFORMS:
            await source.docker_build(platform=platform).sync()
        packaged = _package_chart(source.directory(CHART_DIR), registry, version)
        return packaged.directory("/out")

    @function
    async def push_helm(
        self,
        source: Annotated[dagger.Directory, Ignore(SOURCE_IGNORE)],
        helm_username: dagger.Secret,
        helm_password: dagger.Secret,
        registry: str = "quay.io/weka.io/weka-nri-cpuset",
        helm_registry: str = "quay.io/weka.io/helm",
        version: str = "",
    ) -> str:
        """Publishes the plugin image, then packages and pushes the chart to
        an OCI Helm registry with the chart's image reference pinned to that
        exact just-published image — a `helm install` of the pushed chart with
        zero further --set flags deploys exactly the image it was packaged
        with.

        Reuses the same image-publish path as `publish` (via the shared
        _publish_image helper — no duplicated build/tag/publish logic) and
        awaits it to completion before packaging the chart, so "image pushed
        before chart push" holds by construction.

        Args:
            helm_username: OCI Helm registry username.
            helm_password: OCI Helm registry password.
            registry: Image registry:repo the chart gets pinned to (same
                target `publish` would use).
            helm_registry: OCI Helm registry base, e.g. quay.io/weka.io/helm.
            version: Explicit version stamp for BOTH the image tag and the
                chart version/appVersion (e.g. a semver tag from the release
                workflow). Empty = content-hash scheme (v999.0.0-<sha12>).
        """
        image_name, version = await _publish_image(source, registry, version)

        chart_ref = await _package_and_push_chart(
            source.directory(CHART_DIR), CHART_NAME, registry, version,
            helm_registry, helm_username, helm_password,
        )

        return (
            f"Published weka-nri-cpuset image: {image_name}\n"
            f"Published Helm chart: {chart_ref} (pinned to image {image_name})"
        )
