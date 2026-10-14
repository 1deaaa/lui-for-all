from app.llm.agent_matchbox.redeem_code_services import _CODE_CHARS, _generate_code


def test_redeem_code_uses_expected_alphabet_and_length():
    code = _generate_code()

    assert len(code) == 20
    assert all(char in _CODE_CHARS for char in code)
