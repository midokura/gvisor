load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "residency",
    srcs = ["residency.go"],
    visibility = ["//:sandbox"],
)

go_test(
    name = "residency_test",
    size = "small",
    srcs = ["residency_test.go"],
    library = ":residency",
)
