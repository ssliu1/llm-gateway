#!/bin/bash
# usage: pull.sh FROM TO   (positions in order.txt, two at a time)
cd "$(dirname "$0")"
sed -n "$1,$2p" order.txt | sed 's/__/_1776_/' | xargs -P 2 -I{} docker pull -q --platform linux/amd64 "docker.io/swebench/sweb.eval.x86_64.{}:latest"
