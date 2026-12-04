#!/usr/bin/env bash

## semver.bash
#
# This script is for dealing with SemVer (semver.org) values: getting, building, validating, splitting/parsing.
# The "getting" of a semver is implemented as a parser of project metafiles (pom.xml/package.json) searching for
#  a version number, combined with `date` providing a current timestamp (should a developer want to tag an image
#  out of his current working directory w/o pushing changes just yet), combined with `git` providing a current
#  commits hash.
#
# Script dependencies are listed below. Functions are implemented to avoid using subshels where possible, so function
#  return values are stored in a `${_r}` variable rather than echoed to the stdout, acting much like an %eax register.
#
# The script can behaviour be controlled by CLI arguments or env variables or a combination of both.

: <<-DEPENDENCIES
+ bash
+ git
+ date
+ sed
+ xmlstarlet
+ jq
DEPENDENCIES

IFS='' read -r -d '' USAGE <<USAGE
Usage:

  ${0##*/} --get [--no-commit] [--no-ts] [--src <path>]   -- get a SemVer of a git project. Currently supports maven and npm projects
    --no-commit  -- do not include commit hash in build info
    --no-ts      -- do not include current timestamp in build info
    --src <path> -- directory the source code is stored in (default is \${PWD})
  ${0##*/} --build --maj <maj> --min <min> --patch <patch> [--rel <release>] [--bld <build>]  -- build a SemVer using given components
  ${0##*/} --check <version> -- validate a SemVer against its regex
  ${0##*/} --parse <version> -- parse a SemVer

  ${0##*/} --help         -- print this usage info
USAGE

if [ "${DEBUG:-false}" = true ] ; then set -x ; fi

NL=$'\n'
ACTION=${ACTION:-help}
TS_FORMAT=${TS_FORMAT:-"+%Y%m%dT%H%M%S"}
REPO_ROOT=${REPO_ROOT:-$(git rev-parse --show-toplevel)}


## Parsing CLI arguments,
## setting stage for the execution
while [ -n "${1}" ] ; do
  case "${1}" in
    --get) ACTION="get";;
    --no-commit) NO_COMMIT=true;;
    --no-ts) NO_TS=true;;
    --src) DIR=${2:?Missing src}; [ -d "${DIR}" ] || { echo "Cannot find directory '${DIR}'" >&2; exit 1; };shift;;

    --check) ACTION="check";SEMVER=${2:?Cannot check SemVer. Missing version to check};shift;;

    --parse) ACTION="parse";SEMVER=${2:?Cannot parse. Missing version};shift;;

    --build) ACTION="build";;
    --maj) V_MAJ=${2:?Missing maj value};shift;;
    --min) V_MIN=${2:?Missing min value};shift;;
    --patch) V_PATCH=${2:?Missing patch value};shift;;
    --rel) V_REL=${2:?Missing rel value};shift;;
    --bld) V_BUILD=${2:?Missing bld value};shift;;

    -h|--help) echo "${USAGE}" >&2; exit 0;;

    --debug) set -x;;

    *) echo "Unknown argument: ${1}" >&2; exit 1
  esac
  shift
done


## Get the version part of the semver
## by analyzing project files
## searching for pom.xml or package.json
get_version() {
  if [ -n "${VERSION}" ] ; then _r=${VERSION}; return 0; fi;
  version=""
  if find_file_upwards pom.xml ; then
    version=$(xmlstarlet sel -t -v "/*[local-name()='project']/*[local-name()='version']" "${_r}")
  elif find_file_upwards package.json ; then
    version=$(jq -j '.version' "${_r}")
  elif find_file_upwards VERSION ; then
      IFS= read -r version < "${_r}" || [ -n "${version}" ]
      version=${version%$'\r'}
      version=${version#"${version%%[![:space:]]*}"}
      version=${version%"${version##*[![:space:]]}"}
  else
    _r=""
    return 1
  fi
  _r=${version}
  return 0
}


## Traverse the directory tree upwards
## starting from ${2}, ${DIR} or ${CWD},
## searching for a file named ${1}.
## If found, a full path is returned
find_file_upwards() {
  local file_name=${1:?Cannot search for file/directory. Filename not provided}
  local dir="${2:-${DIR:-${PWD}}}"
  local last_dir="${REPO_ROOT}"

  _r=$(
    while [ "${dir}" != "${last_dir}" ] ; do
      if [ -e "${dir}/${file_name}" ] ; then echo "${dir}/${file_name}"; return 0; fi
      last_dir=${dir}
      cd ..
      dir=${CWD}
    done
    return 1
  )
  return $?
}


## Get the build part of semver.
## By default build is assembled by
## concatenating current timestamp
## and a current commit hash
get_build() {
  local rev
  local ts
  local parts=""
  local ver=""

  if [ "${NO_TS:-false}" = "false" ] ; then
    ts=$(TZ=UTC date "${TS_FORMAT}" || echo "000000000");
    parts="${parts} ${ts}";
  fi
  if [ "${NO_COMMIT:-false}" = "false" ] ; then
    rev=$(cd "${DIR:-${CWD}}">/dev/null && git rev-parse --short HEAD || echo "norepo");
    parts="${parts} ${rev}";
  fi

  for part in ${parts} ; do ver="${ver:+${ver}-}${part}"; done

  _r=${ver//${NL}}
}


## Get a full semver by analyzing
## contents of ${DIR} or ${CWD}
get_full() {
  get_version || { echo "Cannot obtain VERSION" >&2; return 1; }
  local ver=${_r}

  get_build || { echo "Cannot obtain BUILD" >&2; return 1; }
  local build=${_r}

  _r="${ver:?Cannot build SemVer. Version missing}${build:++${build}}"
}


## Validate and parse a semver and expose
## expose its parts through global vars:
##
## V_MAJ V_MIN V_PATCH V_REL V_BUILD
parse() {
  _r=""
#  local maj min patch rel build
  local semver=${1:?Cannot parse SemVer. Not provided}
  local pattern='^([0-9]+)\.([0-9]+)\.([0-9]+)(-([a-zA-Z0-9-]+))?([+-]([a-zA-Z0-9-]+))?$'
  local parsed
  parsed=$(sed -nr "s/${pattern}/\1%\2%\3%\5%\7/p" <<<"${semver}")
   if [ $? != 0 ] || [ -z "${parsed}" ] ; then
    echo "Cannot parse SemVer '${semver}' with regexp /${pattern}/" >&2
    return 1
  fi

  IFS='%' read -d'' -r V_MAJ V_MIN V_PATCH V_REL V_BUILD junk <<<"${parsed}"
  [ -z     "${junk}" ] || { echo "Junk data in semver '${semver}': ${junk}"    >&2; return 1; }

  [ -n    "${V_MAJ}" ] || { echo "Missing major version in semver '${semver}'" >&2; return 1; }
  [ -n    "${V_MIN}" ] || { echo "Missing minor version in semver '${semver}'" >&2; return 1; }
  [ -n  "${V_PATCH}" ] || { echo "Missing patch version in semver '${semver}'" >&2; return 1; }

  build "${V_MAJ}" "${V_MIN}" "${V_PATCH}" "${V_REL}" "${V_BUILD}"
  return $?
}


## Build a semver out of its components
build() {
  local maj=${1:?Cannot build SemVer. Major version missing}
  local min=${2:?Cannot build SemVer. Minor version missing}
  local patch=${3:?Cannot build SemVer. Patch version missing}
  local rel=${4:-}
  local build=${5:-}

  _r="${maj}.${min}.${patch}${rel:+-${rel}}${build:++${build}}"
}


## Attempt to parse a semver. If it fails,
## treat semver as invalid
is_valid() {
  local semver=${1:?Cannot validate. Missing SemVer}

  parse "${semver}" || return 1
  local parsed=${_r}

  return 0
}


## High level functions, dedicated for each action. These functions do not return - they exit

action_get() {
  get_full || {
    echo "Cannot get SemVer" >&2;
    exit 1;
  }
  local semver=${_r}

  is_valid "${semver}" || {
    echo "SemVer appears to be invalid: ${semver}" >&2
    exit 1
  }

  echo "${semver}"
  exit 0
}

action_help() {
  echo "${USAGE}" >&2
  exit 1
}

action_check() {
  is_valid "${SEMVER}" && echo "OK"
  exit $?
}

action_build() {
  build "${V_MAJ}" "${V_MIN}" "${V_PATCH}" "${V_REL}" "${V_BUILD}" || exit $?
  echo "${_r}"
  exit 0
}

action_parse() {
  parse "${SEMVER}" || exit $?
  _r="\
    maj=${maj}
    min=${min}
    patch=${patch}
    rel=${rel}
    build=${build}\
  "
  echo "${_r// }"date
  exit 0
}

main() {
  case "${ACTION:?Action not specified. See --help}" in
    get) action_get;;
    check) action_check;;
    build) action_build ;;
    parse) action_parse ;;
    help) action_help ;;
    *) echo "Unknown action: '${ACTION}'"; action_help;;
  esac
}


main
