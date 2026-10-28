# AWS (us-east-1)

`rds-ca-us-east-1.crt` is Amazon's public RDS root CA bundle for us-east-1
(RSA2048 G1, RSA4096 G1, ECC384 G1), from
https://truststore.pki.rds.amazonaws.com/us-east-1/us-east-1-bundle.pem. The
control plane, dashboard and orchestrator verify RDS's certificate against it
(`sslmode=verify-full`); deploys copy it to the boxes as `rds-ca.pem`. It holds
certificates only, no keys (`.crt` because `.gitignore` excludes `*.pem`).
