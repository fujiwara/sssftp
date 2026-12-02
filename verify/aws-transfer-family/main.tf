# The least of AWS Transfer Family that the checks of run.sh need: a bucket,
# a role that lets the service use it, and an SFTP server with one user.
# It costs money while it exists (the server by the hour), so run.sh
# destroys it when it is done.

terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.0"
    }
  }
}

variable "region" {
  description = "Region for the server and the bucket."
  type        = string
  default     = "ap-northeast-1"
}

variable "ssh_public_key" {
  description = "Public key of the SFTP user, in authorized_keys format."
  type        = string
}

provider "aws" {
  region = var.region
  default_tags {
    tags = {
      Project = "sssftp-verify"
    }
  }
}

resource "random_id" "suffix" {
  byte_length = 4
}

locals {
  name = "sssftp-verify-${random_id.suffix.hex}"
  user = "verify"
}

resource "aws_s3_bucket" "this" {
  bucket = local.name
  # the checks leave large objects behind
  force_destroy = true
}

resource "aws_s3_bucket_public_access_block" "this" {
  bucket                  = aws_s3_bucket.this.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_lifecycle_configuration" "this" {
  bucket = aws_s3_bucket.this.id
  rule {
    id     = "abort-incomplete-multipart-uploads"
    status = "Enabled"
    filter {}
    abort_incomplete_multipart_upload {
      days_after_initiation = 1
    }
  }
}

data "aws_iam_policy_document" "assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["transfer.amazonaws.com"]
    }
  }
}

data "aws_iam_policy_document" "bucket" {
  statement {
    actions   = ["s3:ListBucket", "s3:GetBucketLocation", "s3:ListBucketMultipartUploads"]
    resources = [aws_s3_bucket.this.arn]
  }
  statement {
    actions = [
      "s3:GetObject", "s3:PutObject", "s3:DeleteObject",
      "s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
    ]
    resources = ["${aws_s3_bucket.this.arn}/*"]
  }
}

resource "aws_iam_role" "this" {
  name               = local.name
  assume_role_policy = data.aws_iam_policy_document.assume.json
}

resource "aws_iam_role_policy" "this" {
  role   = aws_iam_role.this.id
  policy = data.aws_iam_policy_document.bucket.json
}

resource "aws_transfer_server" "this" {
  protocols              = ["SFTP"]
  domain                 = "S3"
  endpoint_type          = "PUBLIC"
  identity_provider_type = "SERVICE_MANAGED"
  # the server is destroyed with its user still on it
  force_destroy = true
}

resource "aws_transfer_user" "this" {
  server_id           = aws_transfer_server.this.id
  user_name           = local.user
  role                = aws_iam_role.this.arn
  home_directory_type = "PATH"
  home_directory      = "/${aws_s3_bucket.this.id}"
}

resource "aws_transfer_ssh_key" "this" {
  server_id = aws_transfer_server.this.id
  user_name = aws_transfer_user.this.user_name
  body      = trimspace(var.ssh_public_key)
}

output "endpoint" {
  value = aws_transfer_server.this.endpoint
}

output "user" {
  value = aws_transfer_user.this.user_name
}

output "bucket" {
  value = aws_s3_bucket.this.id
}

output "host_key_fingerprint" {
  value = aws_transfer_server.this.host_key_fingerprint
}
