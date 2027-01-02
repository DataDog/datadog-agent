# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Library behind `dda test trigger`: start selected manual jobs on a PR's existing pipeline.

Kept free of `dda` imports so it can be unit tested and reused by a backend later (ACIX-2296).
"""
