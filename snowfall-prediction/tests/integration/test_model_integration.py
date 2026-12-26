import json
from pathlib import Path

from snowfall_prediction.model import load_model, predict
from snowfall_prediction.synthetic import generate_experiments
from snowfall_prediction.training import train


def test_synthetic_training_output_loads_for_inference(tmp_path):
    artifact = tmp_path / "weights.json"
    evaluation = tmp_path / "evaluation.json"
    report = train(
        artifact, evaluation, epochs=2, training_count=40, validation_count=24, test_count=28
    )
    model = load_model(artifact)

    assert report["model_version"] == model.version
    assert evaluation.exists()
    assert sum(report["test"]["deep_learning"]["reference_status_counts"].values()) == 28
    assert report["test"]["constant_mass_baseline"]["actual_recommendations"] == 0

    case = generate_experiments(1)[0]
    result = predict(
        model,
        as_of=case.as_of,
        threshold_kg=case.threshold_kg,
        readings=case.readings,
        hours=case.forecast,
    )
    assert result["status"] in {"candidate", "not_reached", "already_reached", "no_slot"}
    assert all(0 <= slot["score"] <= 1 for slot in result["slots"])
    assert report["uncertainty"] == "unvalidated_on_real_snow"


def test_packaged_artifact_matches_published_comparison():
    evaluation = Path(__file__).parents[2] / "docs" / "synthetic-evaluation.json"
    report = json.loads(evaluation.read_bytes())
    assert report["model_version"] == load_model().version
    test = report["test"]
    assert test["deep_learning"]["cases"] == 200
    assert (
        test["deep_learning"]["exact_decision_matches"]
        > (test["constant_mass_baseline"]["exact_decision_matches"])
    )
    assert (
        len(test["deep_learning"]["late_proposal_examples"])
        == (test["deep_learning"]["proposals_ending_at_or_after_limit"])
    )
