load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "gcgroup",
    srcs = ["gcgroup.go"],
    visibility = ["//:sandbox"],
    deps = ["//pkg/gpusched/memsched"],
)

go_test(
    name = "gcgroup_test",
    size = "small",
    srcs = ["gcgroup_test.go"],
    library = ":gcgroup",
    deps = ["//pkg/gpusched/memsched"],
)
