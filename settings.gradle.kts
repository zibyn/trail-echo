pluginManagement { repositories { google(); mavenCentral(); gradlePluginPortal() } }
// Provisions the JDK 21 the daemon needs (gradle/gradle-daemon-jvm.properties; OpenGen, ADR 0016).
plugins { id("org.gradle.toolchains.foojay-resolver-convention") version "1.0.0" }
dependencyResolutionManagement { repositories { google(); mavenCentral() } }
rootProject.name = "trail-echo"
include(":app", ":shared")
// The Polaris SDK at its pinned commit (scripts/fetch-polaris.sh), composed in and substituted for its Maven coordinate.
val polarisSdk = file("build/polaris/sdk/kmp")
if (!polarisSdk.resolve("settings.gradle.kts").isFile) {
  throw GradleException("Polaris SDK source missing at build/polaris/sdk/kmp: run scripts/fetch-polaris.sh first")
}
includeBuild(polarisSdk) {
  dependencySubstitution {
    substitute(module("com.zibyn.polaris:polaris")).using(project(":"))
  }
}
