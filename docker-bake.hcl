# The Docker images: "docker buildx bake --load" builds them for this machine, and
# "docker buildx bake release" for all the platforms.

variable "VERSION" { default = "dev" }
# Such as ghcr.io/bealerted/, empty for local images.
variable "REGISTRY" { default = "" }
variable "LATEST" { default = false }

variable "PROGRAMS" {
  default = ["bealerted", "ba-dashboard", "ba-display", "ba-incident", "ba-status", "ba-inventory", "ba-action"]
}

group "default" { targets = ["local"] }

target "local" {
  matrix = { program = PROGRAMS }
  name   = program
  target = program
  args   = { VERSION = VERSION }
  tags   = ["${program}:dev"]
}

target "release" {
  matrix    = { program = PROGRAMS }
  name      = "release-${program}"
  inherits  = [program]
  platforms = ["linux/amd64", "linux/arm64", "linux/arm/v7"]
  tags      = concat(["${REGISTRY}${program}:${VERSION}"], LATEST ? ["${REGISTRY}${program}:latest"] : [])
}
