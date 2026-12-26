import json
import subprocess
import sys

from snowfall_prediction.model import load_model


def test_training_cli_exports_loadable_artifact_and_comparison(tmp_path):
    artifact = tmp_path / "weights.json"
    evaluation = tmp_path / "evaluation.json"
    result = subprocess.run(
        [
            sys.executable,
            "-m",
            "snowfall_prediction.training",
            "--artifact",
            str(artifact),
            "--evaluation",
            str(evaluation),
            "--epochs",
            "2",
            "--training-count",
            "40",
            "--validation-count",
            "24",
            "--test-count",
            "28",
        ],
        check=True,
        capture_output=True,
        text=True,
        timeout=20,
    )

    report = json.loads(evaluation.read_bytes())
    assert load_model(artifact).version == report["model_version"]
    assert json.loads(result.stdout)["test"] == report["test"]
    assert report["test"]["deep_learning"]["cases"] == 28
    assert report["configuration"]["forecast_horizon_hours"] == 72
    assert report["source"] == "simulation"
